// SPDX-License-Identifier: Apache-2.0

//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

type realVolumeFilesystem struct{}

// NewVolumeFilesystem returns the real, kernel-backed implementation.
func NewVolumeFilesystem() (VolumeFilesystem, error) {
	if err := quota.Supported(); err != nil {
		return nil, err
	}
	return realVolumeFilesystem{}, nil
}

func (realVolumeFilesystem) Stamp(dir string, projectID uint32) error {
	if err := quota.SetProjectID(dir, projectID); err != nil {
		return fmt.Errorf("stamping %s with project %d: %w", dir, projectID, err)
	}
	return nil
}

func (realVolumeFilesystem) VerifyStamp(dir string) (uint32, error) {
	id, err := quota.GetProjectID(dir)
	if err != nil {
		return 0, fmt.Errorf("reading project ID of %s: %w", dir, err)
	}
	return id, nil
}

func (realVolumeFilesystem) ApplyLimits(poolPath string, projectID uint32, blockLimit, inodeLimit uint64) error {
	if err := quota.SetLimits(poolPath, projectID, blockLimit, inodeLimit); err != nil {
		return fmt.Errorf("applying limits to project %d on %s: %w", projectID, poolPath, err)
	}
	return nil
}

func (realVolumeFilesystem) ReadUsage(poolPath string, projectID uint32) (*VolumeUsage, error) {
	usage, err := quota.GetUsage(poolPath, projectID)
	if err != nil {
		return nil, fmt.Errorf("reading usage of project %d on %s: %w", projectID, poolPath, err)
	}
	return &VolumeUsage{
		BlockBytes: usage.BlockBytes,
		BlockLimit: usage.BlockLimit,
		InodeCount: usage.InodeCount,
		InodeLimit: usage.InodeLimit,
	}, nil
}

func (realVolumeFilesystem) StampTree(
	ctx context.Context, dir string, projectID uint32, opts StampOptions,
) (*StampProgress, error) {
	res, err := quota.StampTree(ctx, dir, projectID, quota.WalkOptions{
		InodesPerSecond: opts.InodesPerSecond,
		ResumeAfterPath: opts.ResumeAfterPath,
	})
	progress := &StampProgress{
		InodesStamped: res.InodesStamped,
		InodesVisited: res.InodesVisited,
		Cursor:        res.Cursor,
		Completed:     res.Completed,
	}
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded):
		// The budget expired: the NORMAL path, not a fault. Report the
		// partial progress -- which carries the cursor -- rather than an
		// error, or every slice of a long walk would look like a fault
		// and the volume would never leave Pending.
	case errors.Is(err, context.Canceled):
		// Not a budget expiry and not a filesystem fault either. ctx is
		// derived from the reconcile context with WithTimeout, and the
		// only thing that cancels it before its deadline is the PARENT:
		// the manager shutting down.
	default:
		return progress, fmt.Errorf("stamping the tree under %s: %w", dir, err)
	}
	return progress, nil
}
