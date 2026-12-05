// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"sync"
	"syscall"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// ErrProjectionReadOnly is returned by the first Sync that finds the files'
// directory on a read-only filesystem, as /etc is on Talos. Later calls skip
// the write and return nil: quota enforcement does not depend on the files.
var ErrProjectionReadOnly = errors.New("the xfs_quota projection files are on a read-only filesystem")

// ProjectionSyncer maintains /etc/projects and /etc/projid so xfs_quota
// reports read as volume names rather than bare numbers while someone is
// debugging.
type ProjectionSyncer struct {
	ProjectsPath string
	ProjidPath   string

	// write replaces volumefs.SyncProjectFiles in tests.
	write func(projectsPath, projidPath string, managed []volumefs.ProjectIDRange, entries []volumefs.ProjectEntry) error

	mu       sync.Mutex
	readOnly bool
}

// Sync rewrites the managed portion of both files from the current set of
// volumes.
func (s *ProjectionSyncer) Sync(
	pools []v1alpha1.LocalVolumePool, volumes []v1alpha1.LocalVolume, nodeID string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readOnly {
		return nil
	}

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

	write := s.write
	if write == nil {
		write = volumefs.SyncProjectFiles
	}
	err := write(s.ProjectsPath, s.ProjidPath, managedRanges(pools), entries)
	if errors.Is(err, syscall.EROFS) {
		s.readOnly = true
		return fmt.Errorf("%w: %w", ErrProjectionReadOnly, err)
	}
	return err
}
