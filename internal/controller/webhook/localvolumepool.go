// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// PoolValidator implements the two LocalVolumePool admission checks
// that CEL structurally cannot express, because both are cross-object.
type PoolValidator struct {
	Reader client.Reader
}

var _ admission.CustomValidator = &PoolValidator{}

func (v *PoolValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	pool, ok := obj.(*v1alpha1.LocalVolumePool)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolumePool, got %T", obj)
	}
	return nil, v.refuseNesting(ctx, pool)
}

// ValidateUpdate re-checks nesting because spec.nodeSelector is MUTABLE.
// spec.path is not (CEL pins it), but widening a selector is a genuine
// way to make two previously disjoint pools land on one node.
func (v *PoolValidator) ValidateUpdate(ctx context.Context, _ runtime.Object, newObj runtime.Object) (admission.Warnings, error) {
	pool, ok := newObj.(*v1alpha1.LocalVolumePool)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolumePool, got %T", newObj)
	}
	return nil, v.refuseNesting(ctx, pool)
}

// ValidateDelete refuses while any LocalVolume still names this pool.
func (v *PoolValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	pool, ok := obj.(*v1alpha1.LocalVolumePool)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolumePool, got %T", obj)
	}

	// A full List with an in-memory filter, because custom field
	// selectors on CRDs need Kubernetes 1.30 and this project's floor is 1.27 --
	// test/api/generated_test.go asserts we declare none.
	var volumes v1alpha1.LocalVolumeList
	if err := v.Reader.List(ctx, &volumes); err != nil {
		return nil, fmt.Errorf("listing volumes to decide whether pool %q may be deleted: %w", pool.Name, err)
	}

	var blocking []string
	for i := range volumes.Items {
		if volumes.Items[i].Spec.PoolName == pool.Name {
			blocking = append(blocking, volumes.Items[i].Name)
		}
	}
	if len(blocking) == 0 {
		return nil, nil
	}

	// Name one and count the rest. A refusal that pastes four hundred
	// volume names is unreadable at a terminal, and the operator's next
	// action is the same either way.
	detail := blocking[0]
	if len(blocking) > 1 {
		detail = fmt.Sprintf("%s and %d more", blocking[0], len(blocking)-1)
	}
	return nil, fmt.Errorf(
		"refusing to delete LocalVolumePool %q: %d volume(s) still reference it (%s). "+
			"Deleting the pool would leave their data on disk with nothing managing it. "+
			"Delete the PersistentVolumeClaims first",
		pool.Name, len(blocking), detail)
}

// refuseNesting rejects a pool whose path nests with an existing pool's
// on any node that could host both.
func (v *PoolValidator) refuseNesting(ctx context.Context, candidate *v1alpha1.LocalVolumePool) error {
	var pools v1alpha1.LocalVolumePoolList
	if err := v.Reader.List(ctx, &pools); err != nil {
		return fmt.Errorf("listing pools to check %q for path nesting: %w", candidate.Name, err)
	}

	for i := range pools.Items {
		other := &pools.Items[i]
		if other.Name == candidate.Name {
			continue // a pool cannot nest with itself
		}
		if !selectorsOverlap(candidate.Spec.NodeSelector, other.Spec.NodeSelector) {
			continue // no node can host both, so their paths are unrelated
		}
		if !pathsNest(candidate.Spec.Path, other.Spec.Path) {
			continue
		}
		return fmt.Errorf(
			"refusing LocalVolumePool %q at path %q: it nests with pool %q at path %q, and their "+
				"nodeSelectors can both select the same node. Nested pools double-count capacity, "+
				"confuse filesystem deduplication, and mix project ID accounting across what look "+
				"like separate budgets. Give them disjoint paths, or nodeSelectors that disagree on "+
				"a shared key",
			candidate.Name, candidate.Spec.Path, other.Name, other.Spec.Path)
	}
	return nil
}
