package common

import (
	"fmt"

	workv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/work/helper"
)

// ValidateExpectedOwners rejects manifestConfigs that the work agent cannot apply safely with an
// expectedOwner: a config that the agent itself rejects, and more than one expectedOwner for the same
// resource.
func ValidateExpectedOwners(configs []workv1.ManifestConfigOption) error {
	seen := map[workv1.ResourceIdentifier]bool{}
	for _, config := range configs {
		if config.ExpectedOwner == nil {
			continue
		}
		id := config.ResourceIdentifier
		if err := helper.ValidateExpectedOwner(id, *config.ExpectedOwner); err != nil {
			return fmt.Errorf("invalid manifestConfigs: %w", err)
		}
		if seen[id] {
			return fmt.Errorf("manifestConfigs declare more than one expectedOwner for group=%q resource=%q namespace=%q name=%q",
				id.Group, id.Resource, id.Namespace, id.Name)
		}
		seen[id] = true
	}
	return nil
}
