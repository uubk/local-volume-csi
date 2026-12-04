// SPDX-License-Identifier: Apache-2.0

package agent

import "context"

// VolumeUsage is one volume's consumption and its applied limits, as the
// kernel reports them. A limit of 0 means unlimited, which is what Account
// mode looks like.
type VolumeUsage struct {
	BlockBytes uint64
	BlockLimit uint64
	InodeCount uint64
	InodeLimit uint64
}

// StampOptions tunes one slice of an adoption walk.
type StampOptions struct {
	// InodesPerSecond throttles it. Zero means unthrottled.
	InodesPerSecond int
	// ResumeAfterPath is the cursor from the previous slice, relative to
	// the volume root. Empty starts from the beginning.
	ResumeAfterPath string
}

// StampProgress is one slice's result.
type StampProgress struct {
	InodesStamped uint64

	// InodesVisited is every entry this slice TRAVERSED, including the
	// ones fast-forwarded past to reach ResumeAfterPath. It is carried
	// across the seam for one reason: it is the only number that makes a
	// stalled slice legible.
	InodesVisited uint64

	// Cursor is the last entry fully handled, relative to the volume
	// root. Persist it and pass it back as ResumeAfterPath.
	Cursor    string
	Completed bool
}

// VolumeFilesystem is the quota half of a volume's lifecycle. The directory
// and descriptor halves live in internal/node/volumefs, which needs no
// Linux-specific syscalls and therefore tests anywhere.
type VolumeFilesystem interface {
	// Stamp assigns a project ID to a volume directory and sets
	// PROJINHERIT so entries created inside afterwards inherit it.
	// Existing contents are NOT affected — that is what makes adopting a
	// populated directory a walk rather than a single call.
	Stamp(dir string, projectID uint32) error

	// VerifyStamp reads the project ID actually on the directory. The
	// reconciler asks the kernel rather than trusting status, because a
	// disagreement is a collision and must fail loudly rather than be
	// silently overwritten.
	VerifyStamp(dir string) (uint32, error)

	// ApplyLimits sets the hard block and inode limits for a project.
	ApplyLimits(poolPath string, projectID uint32, blockLimit, inodeLimit uint64) error

	// ReadUsage reports a project's consumption. Same filesystem-not-
	// directory caveat as ApplyLimits. This works whether or not limits
	// are set, which is what makes Account mode a real kernel-maintained
	// mode rather than a periodic scan.
	//
	// A project the kernel keeps no record of is quota.ErrNoQuotaRecord.
	// Every stamped directory has a record, so for a provisioned volume that
	// is a fault, and for a project ID not yet handed out it means unused.
	ReadUsage(poolPath string, projectID uint32) (*VolumeUsage, error)

	// StampTree assigns the project ID to every pre-existing inode under
	// dir. Stamp above sets PROJINHERIT, which covers everything created
	// AFTERWARDS; this covers what was already there, which is what makes
	// adopting a populated directory a walk rather than a single call.
	StampTree(ctx context.Context, dir string, projectID uint32, opts StampOptions) (*StampProgress, error)
}
