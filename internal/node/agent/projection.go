// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"sync"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// ProjectionSyncer maintains /etc/projects and /etc/projid so xfs_quota
// reports read as volume names rather than bare numbers while someone is
// debugging.
type ProjectionSyncer struct {
	ProjectsPath string
	ProjidPath   string

	mu sync.Mutex
}

// Sync rewrites the managed portion of both files from the current set of
// volumes.
func (s *ProjectionSyncer) Sync(
	pools []v1alpha1.LocalVolumePool, volumes []v1alpha1.LocalVolume, nodeID string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries := make([]volumefs.ProjectEntry, 0, len(volumes))
	for _, volume := range volumes {
		switch {
		case volume.Spec.NodeID != nodeID:
			continue
		case !volume.DeletionTimestamp.IsZero():
			continue
		case volume.Status.ProjectID == 0:
			// Not yet allocated. Zero is XFS's "no project at all", so
			// there is nothing to name.
			continue
		}
		entries = append(entries, volumefs.ProjectEntry{
			ID:   volume.Status.ProjectID,
			Name: volume.Name,
			Path: volume.Spec.Path,
		})
	}

	return volumefs.SyncProjectFiles(s.ProjectsPath, s.ProjidPath, managedRanges(pools), entries)
}
