// SPDX-License-Identifier: Apache-2.0

//go:build linux

package agent

import (
	"fmt"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

type realFilesystem struct{}

// NewPoolFilesystem returns the real, kernel-backed implementation.
func NewPoolFilesystem() (PoolFilesystem, error) {
	if err := quota.Supported(); err != nil {
		return nil, err
	}
	return realFilesystem{}, nil
}

func (realFilesystem) CreateRoot(path string) error {
	return quota.CreatePoolRoot(path)
}

func (realFilesystem) Inspect(path string) (*PoolFacts, error) {
	// CheckUsable is the hard gate: not XFS, no accounting, or no
	// enforcement all fail here with the sentinel and the remedy attached.
	//It must run before anything reads capacity, so a
	// broken pool never produces numbers that look serviceable.
	if err := quota.CheckUsable(path); err != nil {
		return nil, err
	}

	status, err := quota.Probe(path)
	if err != nil {
		return nil, fmt.Errorf("probing %s: %w", path, err)
	}

	capacity, err := quota.GetCapacity(path)
	if err != nil {
		return nil, fmt.Errorf("reading capacity of %s: %w", path, err)
	}

	return &PoolFacts{
		FilesystemID: status.FilesystemID,
		TotalBytes:   capacity.TotalBytes,
		AvailBytes:   capacity.AvailBytes,
		TotalInodes:  capacity.TotalInodes,
		FreeInodes:   capacity.FreeInodes,
		MaxInodes:    capacity.MaxInodes,
		BlockBytes:   capacity.BlockBytes,
	}, nil
}
