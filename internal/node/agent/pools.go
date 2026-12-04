// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"fmt"
	"sort"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// IdentityKeyFor returns the single nodeIdentityKey shared by every pool
// assigned to this node.
func IdentityKeyFor(allPools []v1alpha1.LocalVolumePool) (string, error) {
	// Sort a copy so error messages are deterministic regardless of API list order.
	sorted := make([]v1alpha1.LocalVolumePool, len(allPools))
	copy(sorted, allPools)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	key := ""
	var keyOwner string

	for _, pool := range sorted {
		poolKey := pools.KeyFor(&pool)

		if key == "" {
			key, keyOwner = poolKey, pool.Name
			continue
		}
		if poolKey != key {
			return "", &IdentityError{
				Reason: ReasonConflictingNodeIdentityKey,
				Message: fmt.Sprintf(
					"pools assigned to this node disagree on nodeIdentityKey: "+
						"%q uses %q but %q uses %q; one node cannot have two identities",
					keyOwner, key, pool.Name, poolKey),
			}
		}
	}

	if key == "" {
		return pools.DefaultNodeIdentityKey, nil
	}
	return key, nil
}
