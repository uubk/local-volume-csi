// SPDX-License-Identifier: Apache-2.0

// Package agent implements the per-node agent: it resolves this node's
// identity and the pools assigned to it, inspects their filesystems, and
// publishes the result as LocalVolumeNode.status.
package agent

// PoolFacts is everything the agent needs to know about a pool's
// filesystem. It is a value type with no kernel handles, so it crosses the
// interface boundary cleanly and fakes trivially.
type PoolFacts struct {
	// FilesystemID is st_dev. Pools sharing a filesystem are deduplicated
	// by it before capacity is rolled up, or the same free space is
	// advertised twice.
	FilesystemID uint64

	TotalBytes uint64
	AvailBytes uint64

	// TotalInodes and FreeInodes are statfs f_files and f_ffree, which fall
	// with free space. MaxInodes is what the filesystem's geometry allows,
	// and does not.
	TotalInodes uint64
	FreeInodes  uint64
	MaxInodes   uint64

	// BlockBytes is statfs f_bsize, and provision's enforcement
	// invariant needs it to ask "is this exact limit already on the
	// kernel" without being wrong.
	BlockBytes uint64
}

// PoolFilesystem is the agent's entire view of local storage.
type PoolFilesystem interface {
	// Inspect reports a pool path's capacity, or an error explaining why
	// the path cannot back volumes. The error wraps one of the quota
	// package's sentinels, which conditions.go maps onto Ready reasons.
	Inspect(path string) (*PoolFacts, error)

	// CreateRoot creates a missing pool root when its parent is the mount
	// point of a filesystem that can back a pool. A refusal wraps
	// quota.ErrPathMissing; an existing path is not an error.
	CreateRoot(path string) error
}
