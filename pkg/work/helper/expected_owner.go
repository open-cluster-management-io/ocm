package helper

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/features"
)

// ValidateExpectedOwner rejects an expectedOwner that the ManifestWork or AppliedManifestWork CRD would
// reject, and a resourceIdentifier with wildcards. The work agent can't rely on the CRD alone: a Work from
// a CloudEvents source may skip its validation, and one expectedOwner that the AppliedManifestWork CRD
// rejects makes the status write fail for every resource of the Work.
// An empty adoptionPolicy is valid, because the CRD defaults it to None.
func ValidateExpectedOwner(id workapiv1.ResourceIdentifier, owner workapiv1.ExpectedOwner) error {
	// Same syntax as the CRD patterns, including the 253-character prefix and 63-character name limits.
	if errs := validation.IsQualifiedName(owner.AnnotationKey); len(errs) > 0 {
		return fmt.Errorf("expectedOwner annotationKey %q is not a valid annotation key: %s",
			owner.AnnotationKey, strings.Join(errs, "; "))
	}
	// A missing annotation reads as an empty value, so an empty expected value would match any unannotated object.
	if owner.Value == "" {
		return fmt.Errorf("expectedOwner value must not be empty")
	}
	if id.Resource == "" || id.Name == "" {
		return fmt.Errorf("expectedOwner requires a resourceIdentifier with a resource and a name, got %s", formatIdentifier(id))
	}
	if strings.Contains(id.Group+id.Resource+id.Namespace+id.Name, "*") {
		return fmt.Errorf("expectedOwner requires a resourceIdentifier without wildcards, got %s", formatIdentifier(id))
	}
	switch owner.AdoptionPolicy {
	case "", workapiv1.ExpectedOwnerAdoptionPolicyNone:
	case workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated:
		if id.Group != "" || id.Resource != "namespaces" || id.Namespace != "" {
			return fmt.Errorf("expectedOwner adoptionPolicy %s is only allowed for namespaces in the core group "+
				"with an empty namespace field, got %s", owner.AdoptionPolicy, formatIdentifier(id))
		}
	default:
		return fmt.Errorf("expectedOwner adoptionPolicy %q is not supported", owner.AdoptionPolicy)
	}
	return nil
}

func formatIdentifier(id workapiv1.ResourceIdentifier) string {
	return fmt.Sprintf("group=%q resource=%q namespace=%q name=%q", id.Group, id.Resource, id.Namespace, id.Name)
}

// ValidateExpectedOwners rejects manifestConfigs that the work agent can't apply safely: an expectedOwner
// that ValidateExpectedOwner rejects, and more than one expectedOwner for the same resource. The webhooks and
// the agent both use it, and one invalid config rejects the whole Work: with a mistake in a resourceIdentifier
// the intended manifest would otherwise be applied without an ownership check.
func ValidateExpectedOwners(configs []workapiv1.ManifestConfigOption) error {
	seen := map[workapiv1.ResourceIdentifier]bool{}
	for i := range configs {
		owner, id := configs[i].ExpectedOwner, configs[i].ResourceIdentifier
		if owner == nil {
			continue
		}
		if err := ValidateExpectedOwner(id, *owner); err != nil {
			return fmt.Errorf("invalid manifestConfigs: %w", err)
		}
		if seen[id] {
			return fmt.Errorf("manifestConfigs declare more than one expectedOwner for %s", formatIdentifier(id))
		}
		seen[id] = true
	}
	return nil
}

// ValidateExpectedOwnerTargets rejects a Work whose expectedOwner matches no manifest while a manifest that carries
// its owner annotation is not checked: with a wrong namespace or name in the resourceIdentifier that manifest would
// overwrite the resource of another owner. A config without such a manifest is ignored, because a builder that splits
// manifests over several Works can copy all configs to each of them. The metas are those of the manifests.
func ValidateExpectedOwnerTargets(configs []workapiv1.ManifestConfigOption, manifests []workapiv1.Manifest,
	metas []workapiv1.ManifestResourceMeta) error {
	for i := range configs {
		owner, id := configs[i].ExpectedOwner, configs[i].ResourceIdentifier
		if owner == nil || slices.ContainsFunc(metas, func(m workapiv1.ManifestResourceMeta) bool {
			// A kind that the cluster doesn't have yet has no resource name. It isn't applied before it has one.
			return IdentifierOf(m) == id || (m.Resource == "" && m.Group == id.Group && m.Name == id.Name)
		}) {
			continue
		}
		for _, m := range metas {
			if m.Resource == "" || int(m.Ordinal) >= len(manifests) || FindExpectedOwner(m, configs) != nil {
				continue
			}
			manifest := &unstructured.Unstructured{}
			if err := manifest.UnmarshalJSON(manifests[m.Ordinal].Raw); err != nil {
				continue // It can't be applied.
			}
			if manifest.GetAnnotations()[owner.AnnotationKey] == owner.Value {
				return fmt.Errorf("invalid manifestConfigs: the expectedOwner for %s matches no manifest, and the manifest for %s "+
					"has its owner annotation but no expectedOwner", formatIdentifier(id), formatIdentifier(IdentifierOf(m)))
			}
		}
	}
	return nil
}

// ExpectedOwnerEnabled reports whether the agent checks expected owners for a Work with these configs.
func ExpectedOwnerEnabled(configs []workapiv1.ManifestConfigOption) bool {
	return slices.ContainsFunc(configs, func(config workapiv1.ManifestConfigOption) bool { return config.ExpectedOwner != nil }) &&
		features.SpokeMutableFeatureGate.Enabled(ocmfeature.ManifestWorkExpectedOwner)
}

// FindExpectedOwner returns the expectedOwner declared for a manifest, or nil. The configs must have passed
// ValidateExpectedOwners, so an identifier has no wildcards and at most one config matches.
func FindExpectedOwner(resourceMeta workapiv1.ManifestResourceMeta, configs []workapiv1.ManifestConfigOption) *workapiv1.ExpectedOwner {
	for i := range configs {
		if configs[i].ExpectedOwner == nil || configs[i].ResourceIdentifier != IdentifierOf(resourceMeta) {
			continue
		}
		owner := *configs[i].ExpectedOwner
		if owner.AdoptionPolicy == "" {
			// The CRD default. Set it here too, so the AppliedManifestWork status matches what the API server stores.
			owner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyNone
		}
		return &owner
	}
	return nil
}

// IdentifierOf returns the identifier of the resource that a manifest declares.
func IdentifierOf(resourceMeta workapiv1.ManifestResourceMeta) workapiv1.ResourceIdentifier {
	return workapiv1.ResourceIdentifier{
		Group:     resourceMeta.Group,
		Resource:  resourceMeta.Resource,
		Namespace: resourceMeta.Namespace,
		Name:      resourceMeta.Name,
	}
}

// Truncate shortens s to at most limit characters, counted like a CRD maxLength. It never splits a UTF-8 rune.
func Truncate(s string, limit int) string {
	const suffix = "..."
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-len(suffix)]) + suffix
}

// ExpectedOwnerHash is a stable digest of an expected owner and the field manager that applies for it, short enough
// for a field manager name.
func ExpectedOwnerHash(owner workapiv1.ExpectedOwner, fieldManager string) string {
	h := sha256.Sum256([]byte(owner.AnnotationKey + "=" + owner.Value + "\n" + fieldManager))
	return hex.EncodeToString(h[:16])
}
