package helper

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	workapiv1 "open-cluster-management.io/api/work/v1"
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

// FindExpectedOwner returns the expectedOwner declared for a manifest. Unlike FindManifestConfiguration,
// it only accepts a config whose resourceIdentifier names exactly one object, and it fails when two
// matching configs declare different owners, so a wildcard config can never decide the owner.
// It also fails if ValidateExpectedOwner rejects any config with an expectedOwner, even one that doesn't
// match this manifest. One invalid config rejects every manifest of the Work, as the webhook does.
// Otherwise a mistake in the resourceIdentifier would apply the manifest without an ownership check.
func FindExpectedOwner(resourceMeta workapiv1.ManifestResourceMeta,
	configs []workapiv1.ManifestConfigOption) (*workapiv1.ExpectedOwner, error) {
	var found *workapiv1.ExpectedOwner
	for i := range configs {
		config := &configs[i]
		if config.ExpectedOwner == nil {
			continue
		}
		id := config.ResourceIdentifier
		if err := ValidateExpectedOwner(id, *config.ExpectedOwner); err != nil {
			return nil, err
		}
		if !resourceMatch(resourceMeta, id) {
			continue
		}
		owner := *config.ExpectedOwner
		if owner.AdoptionPolicy == "" {
			// The CRD default. Set it here too, so the AppliedManifestWork status matches what the API server stores.
			owner.AdoptionPolicy = workapiv1.ExpectedOwnerAdoptionPolicyNone
		}
		if found != nil && *found != owner {
			return nil, fmt.Errorf("manifestConfigs declare more than one expectedOwner for %s/%s",
				id.Namespace, id.Name)
		}
		found = &owner
	}
	return found, nil
}

// ExpectedOwnerHash is a stable digest of an expected owner, short enough for a field manager name.
func ExpectedOwnerHash(owner workapiv1.ExpectedOwner) string {
	h := sha256.Sum256([]byte(owner.AnnotationKey + "=" + owner.Value))
	return hex.EncodeToString(h[:16])
}
