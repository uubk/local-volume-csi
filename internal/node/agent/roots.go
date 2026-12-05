// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// inspectOrCreate inspects a pool root and, when it is missing, creates it if
// MissingRootAction allows. roots is the node's status.poolRoots as last
// published; volumes are the LocalVolumes assigned to this node.
func (r *NodeReconciler) inspectOrCreate(
	ctx context.Context, pool v1alpha1.LocalVolumePool,
	roots []v1alpha1.PoolRootRecord, volumes []v1alpha1.LocalVolume,
) (*PoolFacts, error) {
	path := r.hostPath(pool.Spec.Path)
	facts, err := r.FS.Inspect(path)
	if !errors.Is(err, quota.ErrPathMissing) {
		return facts, err
	}

	record := findRoot(roots, pool.Spec.Path)
	count := aggregateVolumes(volumes, pool.Name).volumeCount
	switch pools.MissingRootAction(record != nil, count) {
	case pools.RootSeenBefore:
		return nil, &PoolRootLostError{Message: fmt.Sprintf(
			"%s does not exist, but this node has had it since %s; check that its filesystem "+
				"is mounted (findmnt -T %s). The agent will not recreate it. If the disk was "+
				"replaced on purpose, delete this LocalVolumeNode to clear the record",
			pool.Spec.Path, record.FirstSeenAt.UTC().Format("2006-01-02T15:04:05Z"), pool.Spec.Path)}
	case pools.RootHasVolumes:
		return nil, &PoolRootLostError{Message: fmt.Sprintf(
			"%s does not exist, but %d volumes are assigned to this pool on this node; check "+
				"that its filesystem is mounted (findmnt -T %s). The agent will not recreate it",
			pool.Spec.Path, count, pool.Spec.Path)}
	}

	if err := r.FS.CreateRoot(path); err != nil {
		return nil, err
	}
	log.FromContext(ctx).Info("created pool root", "pool", pool.Name, "path", pool.Spec.Path)
	return r.FS.Inspect(path)
}

func findRoot(roots []v1alpha1.PoolRootRecord, path string) *v1alpha1.PoolRootRecord {
	for i := range roots {
		if roots[i].Path == path {
			return &roots[i]
		}
	}
	return nil
}

// addRoot returns roots with path recorded, keeping an existing entry as is.
func addRoot(roots []v1alpha1.PoolRootRecord, path string, now metav1.Time) []v1alpha1.PoolRootRecord {
	if findRoot(roots, path) != nil {
		return roots
	}
	return mergeRoots(roots, []v1alpha1.PoolRootRecord{{Path: path, FirstSeenAt: now}})
}

// mergeRoots returns the union of two record lists, sorted by path. Where
// both list a path, the earlier firstSeenAt wins.
func mergeRoots(a, b []v1alpha1.PoolRootRecord) []v1alpha1.PoolRootRecord {
	byPath := make(map[string]v1alpha1.PoolRootRecord, len(a)+len(b))
	for _, list := range [][]v1alpha1.PoolRootRecord{a, b} {
		for _, record := range list {
			if existing, ok := byPath[record.Path]; ok && !record.FirstSeenAt.Before(&existing.FirstSeenAt) {
				continue
			}
			byPath[record.Path] = record
		}
	}
	if len(byPath) == 0 {
		return nil
	}
	out := make([]v1alpha1.PoolRootRecord, 0, len(byPath))
	for _, record := range byPath {
		out = append(out, record)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
