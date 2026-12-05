// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

type fakeResult struct {
	facts PoolFacts
	err   error
}

// fakeFilesystem serves pre-programmed answers per path. Every test in
// this package that is not about real syscalls uses it.
type fakeFilesystem struct {
	results map[string]fakeResult

	// created is what Inspect returns for a path after CreateRoot on it.
	created     map[string]fakeResult
	createErr   error
	createCalls []string
}

func (f *fakeFilesystem) Inspect(path string) (*PoolFacts, error) {
	result, ok := f.results[path]
	if !ok {
		// Deliberately an error, not a zero value. A zero PoolFacts is
		// indistinguishable from a real empty filesystem, so returning one
		// would let a test assert on numbers that no code path produced.
		return nil, fmt.Errorf("fakeFilesystem: no result configured for %q", path)
	}
	if result.err != nil {
		return nil, result.err
	}
	facts := result.facts
	return &facts, nil
}

// countingReader records how many List calls reach the uncached reader.
type countingReader struct {
	client.Reader
	lists int
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, list, opts...)
}

// errReader fails every List call, standing in for an apiserver blip during
// the duplicate scan. Used to prove the scan's failure handling: a failed
// scan must leave a standing duplicateFault alone and must not advance
// lastDuplicateScan.
type errReader struct {
	client.Reader
	err error
}

func (e *errReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return e.err
}

// fakeVolumeFilesystem records stamps and limits in memory.
type fakeVolumeFilesystem struct {
	stamps map[string]uint32
	limits map[uint32]VolumeUsage

	stampErr     error
	verifyErr    error
	limitsErr    error
	readUsageErr error

	// stampTreeResults is a queue of pre-programmed StampTree answers,
	// consumed one per call; once exhausted the last entry repeats. Nil
	// (the zero value) means "complete in one slice", which is what
	// every test not specifically about the walk itself wants.
	stampTreeResults []*StampProgress
	stampTreeErr     error
	// stampTreeBlocks, when set, makes StampTree block until ctx is
	// cancelled instead of returning immediately -- standing in for a
	// walk still in progress when its budget expires.
	stampTreeBlocks bool

	// measureOnDisk makes ReadUsage MEASURE the volume's real directory
	// instead of replaying a seeded number, and it exists to close the
	// fixture trap of asserting against a number the fixture itself supplied.
	measureOnDisk bool

	// stampCalls records every StampTree invocation's arguments, in
	// order, so a test can assert what ResumeAfterPath a resumed slice
	// was actually handed rather than only the final phase.
	stampMu    sync.Mutex
	stampCalls []stampCall

	// readUsageCalls counts ReadUsage. The adopted-and-enforcing path
	// takes a SECOND read before ApplyLimits; every other path must take
	// exactly one, and that is the assertion proving the native path
	// costs no extra syscall.
	readUsageCalls int
}

// blockedCursor is what stampTreeBlocks hands back: any value that is
// not the ResumeAfterPath it was given, so the slice reads as
// interrupted-having-made-progress rather than as a stall.
const blockedCursor = "interrupted/partway"

// stampCall is one recorded StampTree invocation.
type stampCall struct {
	dir       string
	projectID uint32
	opts      StampOptions
}

func newFakeVolumeFilesystem() *fakeVolumeFilesystem {
	return &fakeVolumeFilesystem{
		stamps: map[string]uint32{},
		limits: map[uint32]VolumeUsage{},
	}
}

func (f *fakeVolumeFilesystem) Stamp(dir string, projectID uint32) error {
	if f.stampErr != nil {
		return f.stampErr
	}
	f.stamps[dir] = projectID
	return nil
}

// An unstamped directory reports project 0, which is what the kernel
// reports for a directory that was never stamped — not an error.
func (f *fakeVolumeFilesystem) VerifyStamp(dir string) (uint32, error) {
	if f.verifyErr != nil {
		return 0, f.verifyErr
	}
	return f.stamps[dir], nil
}

// fakeBlockBytes is the block size this fake models, and it is the same
// value provisionFixture publishes in PoolFacts.BlockBytes. The two must
// agree: the fake stands in for the kernel and the facts stand in for
// statfs, so a fixture where they disagree is modelling a machine that
// does not exist.
const fakeBlockBytes = 4096

// ApplyLimits stores the block limit ROUNDED UP to a whole block, the
// way the kernel provably does, and this is not a detail.
func (f *fakeVolumeFilesystem) ApplyLimits(_ string, projectID uint32, blockLimit, inodeLimit uint64) error {
	if f.limitsErr != nil {
		return f.limitsErr
	}
	usage := f.limits[projectID]
	usage.BlockLimit = roundUpToBlock(blockLimit)
	usage.InodeLimit = inodeLimit
	f.limits[projectID] = usage
	return nil
}

// roundUpToBlock is the kernel's rounding. Zero stays zero, because zero
// means UNLIMITED rather than "the smallest possible limit".
func roundUpToBlock(bytes uint64) uint64 {
	if bytes == 0 {
		return 0
	}
	return ((bytes + fakeBlockBytes - 1) / fakeBlockBytes) * fakeBlockBytes
}

func (f *fakeVolumeFilesystem) ReadUsage(_ string, projectID uint32) (*VolumeUsage, error) {
	f.stampMu.Lock()
	f.readUsageCalls++
	f.stampMu.Unlock()

	if f.readUsageErr != nil {
		return nil, f.readUsageErr
	}

	// The LIMITS are whatever ApplyLimits last wrote -- that is what the
	// kernel would hold. The USAGE is measured, when measureOnDisk says
	// so, from the directory that project is actually stamped on.
	usage, recorded := f.limits[projectID]
	if !recorded && !f.stamped(projectID) {
		// What the kernel answers for a project with neither files nor
		// limits.
		return nil, fmt.Errorf("fakeVolumeFilesystem: project %d: %w", projectID, quota.ErrNoQuotaRecord)
	}
	if f.measureOnDisk {
		usage.BlockBytes, usage.InodeCount = f.measure(projectID)
	}
	return &usage, nil
}

// stamped reports whether any directory carries the project.
func (f *fakeVolumeFilesystem) stamped(projectID uint32) bool {
	for _, id := range f.stamps {
		if id == projectID {
			return true
		}
	}
	return false
}

// readUsageCount returns how many times ReadUsage has been called.
func (f *fakeVolumeFilesystem) readUsageCount() int {
	f.stampMu.Lock()
	defer f.stampMu.Unlock()
	return f.readUsageCalls
}

// measure sums the apparent size and the entry count of the directory
// this project is stamped on. A project with no stamped directory reads
// zero, exactly as the kernel reports a project nothing was stamped
// into.
func (f *fakeVolumeFilesystem) measure(projectID uint32) (blockBytes, inodeCount uint64) {
	dir := ""
	for path, id := range f.stamps {
		if id == projectID {
			dir = path
			break
		}
	}
	if dir == "" {
		return 0, 0
	}
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		inodeCount++
		if entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			blockBytes += uint64(info.Size())
		}
		return nil
	})
	return blockBytes, inodeCount
}

// StampTree records the call and returns whatever this fake is
// programmed to. The default -- no queued results, no block, no error --
// completes the walk in a single slice, which is what every test not
// specifically about the walk itself wants.
func (f *fakeVolumeFilesystem) StampTree(
	ctx context.Context, dir string, projectID uint32, opts StampOptions,
) (*StampProgress, error) {
	f.stampMu.Lock()
	f.stampCalls = append(f.stampCalls, stampCall{dir: dir, projectID: projectID, opts: opts})
	f.stampMu.Unlock()

	if f.stampTreeBlocks {
		// Models a walk still running when its context is cancelled --
		// The discriminator. It never finishes on its own; it
		// only returns once something (the budget) cancels ctx.
		<-ctx.Done()
		return &StampProgress{
			InodesStamped: 1,
			InodesVisited: 1,
			Cursor:        blockedCursor,
			Completed:     false,
		}, nil
	}
	if f.stampTreeErr != nil {
		return nil, f.stampTreeErr
	}

	f.stampMu.Lock()
	defer f.stampMu.Unlock()
	if len(f.stampTreeResults) == 0 {
		return &StampProgress{InodesStamped: 1, Cursor: ".", Completed: true}, nil
	}
	next := f.stampTreeResults[0]
	if len(f.stampTreeResults) > 1 {
		f.stampTreeResults = f.stampTreeResults[1:]
	}
	return next, nil
}

// stampTreeCalls returns a copy of every recorded StampTree call, safe to
// read from a test goroutine while another reconcile may still be running
// concurrently (the discriminating test does exactly that).
func (f *fakeVolumeFilesystem) stampTreeCalls() []stampCall {
	f.stampMu.Lock()
	defer f.stampMu.Unlock()
	out := make([]stampCall, len(f.stampCalls))
	copy(out, f.stampCalls)
	return out
}

// CreateRoot records the call and, unless createErr is set, installs the
// result configured in created[path] so the next Inspect sees the new root.
func (f *fakeFilesystem) CreateRoot(path string) error {
	f.createCalls = append(f.createCalls, path)
	if f.createErr != nil {
		return f.createErr
	}
	if result, ok := f.created[path]; ok {
		f.results[path] = result
	}
	return nil
}
