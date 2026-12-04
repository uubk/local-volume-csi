// SPDX-License-Identifier: Apache-2.0

//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// newLoopbackFS gives this file its own real, kernel-backed XFS with
// project quota accounting and enforcement -- the same fixture shape
// internal/linux/quota's own tests use (see limits_test.go's setupProject),
// because volume_linux.go's four wrapping methods and StampTree's
// classification are only real when checked against the kernel itself,
// not against this package's own comments.
func newLoopbackFS(t *testing.T) string {
	t.Helper()
	testutil.RequireRoot(t)
	return testutil.NewFS(t, testutil.Options{SizeMB: 512})
}

func mustMkTree(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRealXFSStampAssignsProjectIDAndInherits(t *testing.T) {
	mnt := newLoopbackFS(t)
	dir := filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := realVolumeFilesystem{}
	if err := fs.Stamp(dir, 6001); err != nil {
		t.Fatalf("Stamp: %v", err)
	}

	id, err := fs.VerifyStamp(dir)
	if err != nil {
		t.Fatalf("VerifyStamp: %v", err)
	}
	if id != 6001 {
		t.Errorf("VerifyStamp = %d, want 6001", id)
	}

	// A file created AFTER Stamp must inherit the project via
	// PROJINHERIT -- that asymmetry (existing contents do NOT inherit)
	// is exactly why StampTree's walk has to exist at all.
	childPath := filepath.Join(dir, "child")
	f, err := os.Create(childPath)
	if err != nil {
		t.Fatal(err)
	}
	// Created empty and never written to: the assertion is the projid the
	// kernel inherited onto the new inode, which GetProjectID below reads back
	// and which a failed Close could not undo.
	_ = f.Close()
	childID, err := quota.GetProjectID(childPath)
	if err != nil {
		t.Fatal(err)
	}
	if childID != 6001 {
		t.Errorf("child's inherited projid = %d, want 6001 (PROJINHERIT not honoured)", childID)
	}
}

func TestRealXFSStampWrapsAnUnderlyingError(t *testing.T) {
	mnt := newLoopbackFS(t)
	missing := filepath.Join(mnt, "does-not-exist")

	fs := realVolumeFilesystem{}
	err := fs.Stamp(missing, 6002)
	if err == nil {
		t.Fatal("Stamp on a missing directory: want an error, got nil")
	}
	requireWrapsErrno(t, err, syscall.ENOENT)
}

func TestRealXFSVerifyStampWrapsAnUnderlyingError(t *testing.T) {
	mnt := newLoopbackFS(t)
	missing := filepath.Join(mnt, "does-not-exist")

	fs := realVolumeFilesystem{}
	_, err := fs.VerifyStamp(missing)
	if err == nil {
		t.Fatal("VerifyStamp on a missing directory: want an error, got nil")
	}
	requireWrapsErrno(t, err, syscall.ENOENT)
}

func TestRealXFSApplyLimitsSetsKernelHardLimits(t *testing.T) {
	mnt := newLoopbackFS(t)
	const id = 6003

	fs := realVolumeFilesystem{}
	if err := fs.ApplyLimits(mnt, id, 8<<20, 100); err != nil {
		t.Fatalf("ApplyLimits: %v", err)
	}

	u, err := quota.GetUsage(mnt, id)
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if u.InodeLimit != 100 {
		t.Errorf("InodeLimit = %d, want 100", u.InodeLimit)
	}
	if u.BlockLimit == 0 {
		t.Errorf("BlockLimit = 0 (unlimited), want a real limit around 8 MiB")
	}
}

func TestRealXFSApplyLimitsWrapsAnUnderlyingError(t *testing.T) {
	fs := realVolumeFilesystem{}
	err := fs.ApplyLimits("/does/not/exist-at-all", 6004, 100, 100)
	if err == nil {
		t.Fatal("ApplyLimits against a missing filesystem path: want an error, got nil")
	}
	requireWrapsErrno(t, err, syscall.ENOENT)
}

func TestRealXFSReadUsageReportsWhatApplyLimitsSet(t *testing.T) {
	mnt := newLoopbackFS(t)
	const id = 6005
	dir := filepath.Join(mnt, "vol5")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := realVolumeFilesystem{}
	if err := fs.Stamp(dir, id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data"), make([]byte, 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	syscall.Sync()

	if err := fs.ApplyLimits(mnt, id, 16<<20, 50); err != nil {
		t.Fatalf("ApplyLimits: %v", err)
	}

	u, err := fs.ReadUsage(mnt, id)
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}
	if u.BlockLimit == 0 {
		t.Error("BlockLimit = 0, want the limit ApplyLimits just set")
	}
	if u.BlockBytes < 2<<20 {
		t.Errorf("BlockBytes = %d, want at least the 2 MiB written", u.BlockBytes)
	}
	if u.InodeLimit != 50 {
		t.Errorf("InodeLimit = %d, want 50", u.InodeLimit)
	}
}

func TestRealXFSReadUsageWrapsAnUnderlyingError(t *testing.T) {
	fs := realVolumeFilesystem{}
	_, err := fs.ReadUsage("/does/not/exist-at-all", 6006)
	if err == nil {
		t.Fatal("ReadUsage against a missing filesystem path: want an error, got nil")
	}
	requireWrapsErrno(t, err, syscall.ENOENT)
}

// ---------------------------------------------------------------------
// StampTree's three-way classification, checked against what was measured on the
// kernel rather than against this file's own comments.
//
// The errno XFS returns for a genuinely over-quota project is ENOSPC, not EDQUOT, and
// it arrives on an allocating call. StampTree's own syscall is a project reassignment
// of blocks that already exist, which runs through XFS's chown-reservation path and is
// exempt from the target project's hard limit.
//
// That does not make the mid-walk hazard fictional — it means the WALK is never the
// thing that fails. Precisely because the chown path is exempt, StampTree can drive a
// project's accounted usage straight past its limits reporting success, and the victim
// is the tenant's next ordinary allocating write.
//
// What does reach the fault branch in production is an ordinary filesystem error
// unrelated to quota, which the unclassified-error test exercises with a deterministic
// ENOENT; internal/linux/quota/walk.go tolerates the delete-race shape of ENOENT explicitly.
// ---------------------------------------------------------------------

func TestRealXFSStampTreeCompletesNormally(t *testing.T) {
	mnt := newLoopbackFS(t)
	dir := filepath.Join(mnt, "tree")
	mustMkTree(t, dir, 5)

	fs := realVolumeFilesystem{}
	progress, err := fs.StampTree(context.Background(), dir, 6101, StampOptions{})
	if err != nil {
		t.Fatalf("StampTree: %v", err)
	}
	if !progress.Completed {
		t.Error("Completed = false, want true for an uninterrupted walk")
	}
	if progress.InodesStamped == 0 {
		t.Error("InodesStamped = 0, want > 0")
	}
}

// TestRealXFSStampTreeBudgetExpiryIsProgressNotAFault is OUTCOME 1 of the
// three-way split: the walk's OWN budget (walkCtx, derived via
// context.WithTimeout in provision.go) expiring is the normal path for a
// large adoption's routine slicing, and must come back as (progress,
// nil) -- never as an error, or every large adoption would fault
// permanently.
func TestRealXFSStampTreeBudgetExpiryIsProgressNotAFault(t *testing.T) {
	mnt := newLoopbackFS(t)
	dir := filepath.Join(mnt, "tree")
	mustMkTree(t, dir, 5)

	parent := context.Background()
	walkCtx, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancel()
	if !errors.Is(walkCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("test setup bug: walkCtx.Err() = %v, want DeadlineExceeded", walkCtx.Err())
	}

	fs := realVolumeFilesystem{}
	progress, err := fs.StampTree(walkCtx, dir, 6102, StampOptions{})
	if err != nil {
		t.Fatalf("StampTree with an already-expired budget returned an error -- a slice "+
			"that merely ran out of time must be reported as progress: %v", err)
	}
	if progress.Completed {
		t.Error("Completed = true with an already-expired deadline")
	}
	if parent.Err() != nil {
		t.Errorf("parent.Err() = %v, want nil -- a slice's OWN budget expiring must not "+
			"poison the reconcile's parent context; that is the signal provision.go uses "+
			"to tell this apart from a shutdown", parent.Err())
	}
}

// TestRealXFSStampTreeParentCancellationIsProgressButPoisonsParent is OUTCOME 2:
// the manager shutting down. volume_linux.go returns the IDENTICAL
// (progress, nil) shape as the budget-expiry case above -- the two are
// only distinguishable by checking the PARENT context afterwards, which
// is exactly what provision.go does (see its comment at the StampTree
// call site).
func TestRealXFSStampTreeParentCancellationIsProgressButPoisonsParent(t *testing.T) {
	mnt := newLoopbackFS(t)
	dir := filepath.Join(mnt, "tree")
	mustMkTree(t, dir, 5)

	parent, parentCancel := context.WithCancel(context.Background())
	parentCancel() // the manager shutting down, before the slice even starts
	walkCtx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	if !errors.Is(walkCtx.Err(), context.Canceled) {
		t.Fatalf("test setup bug: walkCtx.Err() = %v, want Canceled", walkCtx.Err())
	}

	fs := realVolumeFilesystem{}
	progress, err := fs.StampTree(walkCtx, dir, 6103, StampOptions{})
	if err != nil {
		t.Fatalf("StampTree on an already-cancelled parent returned an error -- a shutdown "+
			"must not fault the volume either: %v", err)
	}
	if progress.Completed {
		t.Error("Completed = true on an already-cancelled parent")
	}
	if !errors.Is(parent.Err(), context.Canceled) {
		t.Errorf("parent.Err() = %v, want Canceled -- this is the ONLY signal that lets "+
			"provision.go tell a shutdown apart from an ordinary budget expiry, since "+
			"StampTree returns the identical (progress, nil) shape for both", parent.Err())
	}
}

// TestRealXFSStampTreeUnclassifiedErrorIsReportedAsAFault is OUTCOME 3: a real
// filesystem error, which must be distinguishable from both outcomes
// above or a genuine fault would be silently absorbed as progress and
// retried forever rather than surfaced to an operator.
func TestRealXFSStampTreeUnclassifiedErrorIsReportedAsAFault(t *testing.T) {
	mnt := newLoopbackFS(t)
	missing := filepath.Join(mnt, "does-not-exist-at-all")

	fs := realVolumeFilesystem{}
	progress, err := fs.StampTree(context.Background(), missing, 6104, StampOptions{})
	if err == nil {
		t.Fatal("StampTree over a nonexistent root: want an error, got nil -- this MUST be " +
			"distinguishable from the two interrupted-but-not-a-fault outcomes above")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("a real filesystem fault was classified as a context interruption: %v", err)
	}
	requireWrapsErrno(t, err, syscall.ENOENT)
	if progress == nil {
		t.Fatal("progress = nil, want a non-nil StampProgress even on the fault path")
	}
	if progress.Completed {
		t.Error("Completed = true on a fault path")
	}
}

func TestRealXFSStampTreeChownIsExemptFromTargetProjectQuota(t *testing.T) {
	mnt := newLoopbackFS(t)
	const id = 6105

	// A tree assembled under project 0 (unassigned) -- the shape of a
	// legacy directory nobody has stamped yet.
	dir := filepath.Join(mnt, "adopted")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const files = 20
	for i := 0; i < files; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%02d", i))
		if err := os.WriteFile(p, make([]byte, 512<<10), 0o600); err != nil { // 512 KiB each, 10 MiB total
			t.Fatal(err)
		}
	}
	syscall.Sync()

	// The target project's limits are set BELOW what the tree already
	// holds, BEFORE the walk -- exactly what a re-walk after a prior
	// ApplyLimits pass finds (provision.go applies limits once a
	// previous walk completed; a re-walk of a still-Stamping volume
	// meets that limit already in force).
	fs := realVolumeFilesystem{}
	if err := fs.ApplyLimits(mnt, id, 1<<20, 5); err != nil { // 1 MiB / 5 inodes
		t.Fatalf("ApplyLimits: %v", err)
	}

	progress, err := fs.StampTree(context.Background(), dir, id, StampOptions{})
	if err != nil {
		t.Fatalf("StampTree over a tree far exceeding the target project's already-applied "+
			"hard limits: %v -- if this is now EDQUOT/ENOSPC, the kernel has started "+
			"enforcing quota on project reassignment and every large adoption's re-walk "+
			"will fault permanently", err)
	}
	if !progress.Completed {
		t.Errorf("Completed = false, want true: %+v", progress)
	}
	if progress.InodesStamped != files+1 { // the files, plus the directory itself
		t.Errorf("InodesStamped = %d, want %d", progress.InodesStamped, files+1)
	}

	u, err := quota.GetUsage(mnt, id)
	if err != nil {
		t.Fatal(err)
	}
	if u.BlockBytes <= u.BlockLimit {
		t.Errorf("BlockBytes=%d BlockLimit=%d -- expected usage to end up OVER the limit, "+
			"proving the chown was not throttled to fit it", u.BlockBytes, u.BlockLimit)
	}
	if u.InodeCount <= u.InodeLimit {
		t.Errorf("InodeCount=%d InodeLimit=%d -- expected the same for inodes", u.InodeCount, u.InodeLimit)
	}

	// The corrected half of the story: the chown path
	// being exempt does not mean the hazard is fictional. dir carries
	// PROJINHERIT now (StampTree stamped the directory itself, along
	// with its contents), so a plain new file inside it inherits
	// project id -- and this project is already over BOTH of its hard
	// limits.
	victim := filepath.Join(dir, "victim")
	_, werr := os.OpenFile(victim, os.O_CREATE|os.O_WRONLY, 0o600)
	if werr == nil {
		t.Fatal("creating a new file in a project already over both its hard limits: want " +
			"an error (ENOSPC), got nil -- the walk's chown path being exempt from quota " +
			"does not mean the project's own future writes are")
	}
	requireWrapsErrno(t, werr, syscall.ENOSPC)
}

// ---------------------------------------------------------------------
// A concurrently-deleted entry must not abort the slice. Treating a plain ENOENT from
// an entry the tenant's workload deleted between readdir and open as a hard fault was
// not a permanent failure, but provision.go persists the cursor only on the success
// path — so an aborted slice discards all of its own stamping work and the next slice
// restarts from the same cursor, and a churn file recreated inside each slice's window
// stalls the cursor entirely.
//
// The walk skips an entry that is gone by the time it is opened, and a directory
// that is gone by the time it is listed. The ROOT is excluded: that is the
// VolumeDataMissing case.
// ---------------------------------------------------------------------

// The cursor advances past a file deleted mid-walk without aborting the slice.
func TestRealXFSStampTreeToleratesAFileDeletedMidWalk(t *testing.T) {
	mnt := newLoopbackFS(t)
	dir := filepath.Join(mnt, "tree")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	const total = 100
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("f%03d", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(dir, "f050")

	fs := realVolumeFilesystem{}
	type result struct {
		progress *StampProgress
		err      error
	}
	done := make(chan result, 1)
	go func() {
		p, err := fs.StampTree(context.Background(), dir, 7101, StampOptions{InodesPerSecond: 100})
		done <- result{p, err}
	}()

	time.Sleep(30 * time.Millisecond)
	if err := os.Remove(target); err != nil {
		t.Fatalf("removing %s mid-walk: %v", target, err)
	}

	r := <-done
	if r.err != nil {
		t.Fatalf("StampTree with a file deleted mid-walk returned an error -- a benign "+
			"concurrent deletion (exactly this is expected: the tree mutates "+
			"while the tenant's workload keeps running) must not abort the slice: %v", r.err)
	}
	if !r.progress.Completed {
		t.Error("Completed = false, want true -- the walk must finish past the vanished entry")
	}
	const wantCursor = "f099"
	if r.progress.Cursor != wantCursor {
		t.Errorf("Cursor = %q, want %q -- the walk must not get stuck at the vanished entry",
			r.progress.Cursor, wantCursor)
	}
	// 100 files - 1 vanished + 1 directory = 100.
	if r.progress.InodesStamped != uint64(total) {
		t.Errorf("InodesStamped = %d, want %d (%d files - 1 vanished + 1 directory)",
			r.progress.InodesStamped, total, total)
	}
}

// TestRealXFSStampTreeToleratesADirectoryDeletedMidWalk deletes an
// entire SUBDIRECTORY (with children) out from under a running walk.
func TestRealXFSStampTreeToleratesADirectoryDeletedMidWalk(t *testing.T) {
	mnt := newLoopbackFS(t)
	dir := filepath.Join(mnt, "tree")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	const before = 50
	for i := 0; i < before; i++ {
		name := fmt.Sprintf("a%03d", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mid := filepath.Join(dir, "mid")
	if err := os.MkdirAll(mid, 0o755); err != nil {
		t.Fatal(err)
	}
	// A couple of children so this is a real subtree, not an empty
	// directory. They are never visited at all once "mid" vanishes --
	// correctly, since they vanish with it.
	for i := 0; i < 2; i++ {
		p := filepath.Join(mid, fmt.Sprintf("child%d", i))
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const after = 5
	for i := 0; i < after; i++ {
		name := fmt.Sprintf("z%03d", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fs := realVolumeFilesystem{}
	type result struct {
		progress *StampProgress
		err      error
	}
	done := make(chan result, 1)
	go func() {
		p, err := fs.StampTree(context.Background(), dir, 7102, StampOptions{InodesPerSecond: 100})
		done <- result{p, err}
	}()

	// "mid" is the 51st throttled entry (dir + 50 "a" files ahead of
	// it), reached at roughly 510ms into a 10ms/entry walk -- the same
	// wide margin as the file-deletion test above.
	time.Sleep(30 * time.Millisecond)
	if err := os.RemoveAll(mid); err != nil {
		t.Fatalf("removing %s mid-walk: %v", mid, err)
	}

	r := <-done
	if r.err != nil {
		t.Fatalf("StampTree with a SUBDIRECTORY deleted mid-walk returned an error: %v", r.err)
	}
	if !r.progress.Completed {
		t.Error("Completed = false, want true -- the walk must finish past the vanished subtree")
	}
	const wantCursor = "z004"
	if r.progress.Cursor != wantCursor {
		t.Errorf("Cursor = %q, want %q -- the walk must not get stuck at the vanished subtree",
			r.progress.Cursor, wantCursor)
	}
	// The directory itself (1) + 50 "a" files + 5 "z" files stamped;
	// "mid" itself and its 2 children are never stamped -- "mid"
	// vanished before the walk opened it, so its children were never
	// listed.
	wantStamped := uint64(1 + before + after)
	if r.progress.InodesStamped != wantStamped {
		t.Errorf("InodesStamped = %d, want %d (1 directory + %d + %d)",
			r.progress.InodesStamped, wantStamped, before, after)
	}
}

// Unlike a disappearing child, a root that vanishes after the walk opened it but
// before it is stamped must fault the walk.
func TestRealXFSStampTreeFaultsWhenTheRootVanishesDuringItsOwnSetProjectID(t *testing.T) {
	mnt := newLoopbackFS(t)
	root := filepath.Join(mnt, "tree")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := realVolumeFilesystem{}
	type result struct {
		progress *StampProgress
		err      error
	}
	done := make(chan result, 1)
	go func() {
		p, err := fs.StampTree(context.Background(), root, 7103, StampOptions{InodesPerSecond: 2})
		done <- result{p, err}
	}()

	time.Sleep(150 * time.Millisecond)
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("removing %s mid-walk: %v", root, err)
	}

	r := <-done
	if r.err == nil {
		t.Fatal("StampTree whose ROOT vanished while its own SetProjectID call was still " +
			"throttled: want an error, got nil -- a vanished root must still fault (that is " +
			"the VolumeDataMissing shape, not ordinary tenant churn), and toleration here " +
			"would report a deleted volume's data as fully, successfully stamped")
	}
	if errors.Is(r.err, context.DeadlineExceeded) || errors.Is(r.err, context.Canceled) {
		t.Fatalf("a real filesystem fault was classified as a context interruption: %v", r.err)
	}
	requireWrapsErrno(t, r.err, syscall.ENOENT)
	if r.progress == nil || r.progress.Completed {
		t.Errorf("progress = %+v, want non-nil with Completed = false", r.progress)
	}
}

// requireWrapsErrno fails the test unless err unwraps to want somewhere
// in its chain -- checked by identity against the syscall package's own
// constant, never by matching an error string (that string-matching trap
// is exactly what let ENOSYS get written over a real ENXIO elsewhere on
// this branch).
func requireWrapsErrno(t *testing.T, err error, want syscall.Errno) {
	t.Helper()
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		t.Fatalf("error %v does not wrap a syscall.Errno at all", err)
	}
	if errno != want {
		t.Fatalf("error wraps errno %d (%s), want %d (%s)", errno, errno, want, want)
	}
}
