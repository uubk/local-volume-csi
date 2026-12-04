// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// rawProjectDir creates a fresh XFS volume directory with no project set
// yet, mirroring how a real volume looks before adoption. Unlike
// setupProject, it does not stamp the root first, so anything populated
// inside starts at project 0 and PROJINHERIT never fires for it — the
// genuinely-preexisting-files scenario StampTree exists for.
func rawProjectDir(t *testing.T) (mnt, dir string) {
	t.Helper()
	testutil.RequireRoot(t)
	mnt = testutil.NewFS(t, testutil.Options{SizeMB: 512})
	dir = filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return mnt, dir
}

func populate(t *testing.T, dir string, files int) {
	t.Helper()
	for i := 0; i < files; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%02d", i%5))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(sub, fmt.Sprintf("f%03d", i))
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStampTreeStampsPreexistingFiles(t *testing.T) {
	mnt, dir := setupProject(t, 3001)
	_ = mnt
	populate(t, dir, 40)

	// Re-stamp the root so PROJINHERIT is set, then walk.
	if err := quota.SetProjectID(dir, 3001); err != nil {
		t.Fatal(err)
	}

	res, err := quota.StampTree(context.Background(), dir, 3001, quota.WalkOptions{})
	if err != nil {
		t.Fatalf("StampTree: %v", err)
	}
	if !res.Completed {
		t.Error("walk should report Completed")
	}
	if res.InodesStamped == 0 {
		t.Error("walk stamped nothing")
	}

	// Every file now carries the project.
	err = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		got, err := quota.GetProjectID(p)
		if err != nil {
			return err
		}
		if got != 3001 {
			t.Errorf("%s has project %d, want 3001", p, got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStampTreeIsIdempotent(t *testing.T) {
	_, dir := setupProject(t, 3002)
	populate(t, dir, 20)

	first, err := quota.StampTree(context.Background(), dir, 3002, quota.WalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := quota.StampTree(context.Background(), dir, 3002, quota.WalkOptions{})
	if err != nil {
		t.Fatalf("second walk: %v", err)
	}
	if !second.Completed {
		t.Error("second walk should complete")
	}
	if second.InodesStamped != first.InodesStamped {
		t.Errorf("visited %d then %d; walk should be stable", first.InodesStamped, second.InodesStamped)
	}
}

func TestStampTreeIsInterruptible(t *testing.T) {
	_, dir := setupProject(t, 3003)
	populate(t, dir, 200)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled before we start

	res, err := quota.StampTree(ctx, dir, 3003, quota.WalkOptions{})
	if err == nil {
		t.Fatal("expected context error")
	}
	if res.Completed {
		t.Error("interrupted walk must not report Completed")
	}
}

// TestStampTreeCursorNeverRegressesBelowResumeMark guards the resume
// contract: a caller passes back WalkResult.Cursor as the next call's
// ResumeAfterPath, so a call that handled nothing at all must hand back the
// cursor it was given — not the empty string. Empty means "start from the
// beginning", so a walk that regressed that way would redo the whole tree
// every time it was interrupted early and, on a large tree under a short
// per-reconcile budget, would never finish.
func TestStampTreeCursorNeverRegressesBelowResumeMark(t *testing.T) {
	_, dir := setupProject(t, 3008)
	populate(t, dir, 50)

	const resumeMark = "d02/f027" // a real entry, well inside the tree

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled before StampTree is ever called

	res, err := quota.StampTree(ctx, dir, 3008, quota.WalkOptions{ResumeAfterPath: resumeMark})
	if err == nil {
		t.Fatal("expected context error")
	}
	if res.Completed {
		t.Error("interrupted walk must not report Completed")
	}
	if res.Cursor != resumeMark {
		t.Errorf("Cursor = %q, want the resume mark %q it was given "+
			"(a caller resuming from this value would move backwards, not forwards)",
			res.Cursor, resumeMark)
	}
}

func TestStampTreeThrottles(t *testing.T) {
	_, dir := setupProject(t, 3004)
	populate(t, dir, 30)

	start := time.Now()
	_, err := quota.StampTree(context.Background(), dir, 3004, quota.WalkOptions{
		InodesPerSecond: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	// ~35 inodes at 20/s is at least 1s. Generous lower bound to stay stable
	// under load; the point is that throttling happens at all.
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("walk took %v; throttle at 20 inodes/s was not applied", elapsed)
	}
}

// TestStampTreeResumesAcrossInterruptions chains an interrupted walk back
// together using res.Cursor, the resume field — not either of the counters,
// which are per-call and reset to 0 on every invocation (see the walk.go doc
// comment on WalkResult). Each call gets a fixed, small throttled budget, so
// completing the whole tree genuinely requires several resumes; the cursor
// must advance in walk order every call or the walk never terminates.
func TestStampTreeResumesAcrossInterruptions(t *testing.T) {
	_, dir := rawProjectDir(t)
	populate(t, dir, 80) // 86 entries: root + 5 subdirs + 80 files, all still project 0

	// Stamps the root only (and enables PROJINHERIT going forward); the 85
	// preexisting entries below it are untouched until the walk reaches them.
	if err := quota.SetProjectID(dir, 3005); err != nil {
		t.Fatal(err)
	}

	const rate = 100                      // inodes/sec
	const window = 150 * time.Millisecond // ~15 inodes' throttled budget per call
	const maxCalls = 12                   // correct resume needs ~6; generous margin

	var resumeAfter string
	var calls int
	completed := false
	for calls = 1; calls <= maxCalls; calls++ {
		ctx, cancel := context.WithTimeout(context.Background(), window)
		res, err := quota.StampTree(ctx, dir, 3005, quota.WalkOptions{
			InodesPerSecond: rate,
			ResumeAfterPath: resumeAfter,
		})
		cancel()
		if res.Completed {
			completed = true
			break
		}
		if err == nil {
			t.Fatalf("call %d: not completed but returned no error", calls)
		}
		if resumeAfter != "" && quota.CompareWalkOrder(res.Cursor, resumeAfter) < 0 {
			t.Fatalf("call %d: Cursor=%q regressed below the resume mark %q it started from",
				calls, res.Cursor, resumeAfter)
		}
		resumeAfter = res.Cursor
	}

	if !completed {
		t.Fatalf("walk did not complete within %d resumes (stuck at ResumeAfterPath=%q); "+
			"resume must make forward progress every call", maxCalls, resumeAfter)
	}
	if calls < 3 {
		t.Fatalf("walk completed after only %d call(s); test requires at least two resumes "+
			"(three calls) to exercise the bug this guards against", calls)
	}
	t.Logf("completed after %d calls (%d resumes)", calls, calls-1)

	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		got, gerr := quota.GetProjectID(p)
		if gerr != nil {
			return gerr
		}
		if got != 3005 {
			t.Errorf("%s has project %d, want 3005 (resume left a gap)", p, got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestStampTreeResumesCorrectlyAcrossAMutation is the test that
// distinguishes a path cursor from an index cursor.
func TestStampTreeResumesCorrectlyAcrossAMutation(t *testing.T) {
	_, dir := rawProjectDir(t)

	// 1 root + 5 dirs + 50 files + 5 ".txt" trap siblings = 61 entries,
	// none of them stamped, in walk order:
	// ".", "d0", "d0/f0".."d0/f9", "d0.txt", "d1", "d1/f0",...
	for i := 0; i < 5; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%d", i))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 10; j++ {
			f := filepath.Join(sub, fmt.Sprintf("f%d", j))
			if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		trap := filepath.Join(dir, fmt.Sprintf("d%d.txt", i))
		if err := os.WriteFile(trap, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Stamps the root only (and enables PROJINHERIT going forward); the 60
	// pre-existing entries below it are untouched until the walk reaches
	// them, which is exactly the adoption case.
	if err := quota.SetProjectID(dir, 3009); err != nil {
		t.Fatal(err)
	}

	const rate = 100                      // inodes/sec
	const window = 150 * time.Millisecond // ~15 inodes' throttled budget per call
	const maxCalls = 12                   // correct resume needs ~5; generous margin

	ctx, cancel := context.WithTimeout(context.Background(), window)
	first, err := quota.StampTree(ctx, dir, 3009, quota.WalkOptions{InodesPerSecond: rate})
	cancel()
	if first.Completed {
		t.Fatal("first call walked the whole tree; the budget is too generous to " +
			"pause mid-walk, so this test would not exercise a resume at all")
	}
	if err == nil {
		t.Fatal("first call neither completed nor returned an error")
	}
	t.Logf("first call paused at cursor %q after visiting %d entries (%d stamped)",
		first.Cursor, first.InodesVisited, first.InodesStamped)

	// Delete a regular file ordered STRICTLY BEFORE the cursor -- the one
	// immediately before it, which is the sharpest version of the shift.
	// Under an index cursor every later entry's index now drops by one and
	// the resumed walk fast-forwards one entry too far.
	var victim string
	if err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		if quota.CompareWalkOrder(rel, first.Cursor) < 0 {
			victim = p
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if victim == "" {
		t.Fatalf("no regular file is ordered before the cursor %q, so nothing can be "+
			"deleted to shift the indices; the first call made too little progress "+
			"for this fixture to discriminate", first.Cursor)
	}
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	victimRel, _ := filepath.Rel(dir, victim)
	t.Logf("deleted %q, which is ordered strictly before the cursor", victimRel)

	resumeAfter := first.Cursor
	cursors := []string{first.Cursor}
	completed := false
	var calls int
	for calls = 2; calls <= maxCalls; calls++ {
		ctx, cancel := context.WithTimeout(context.Background(), window)
		res, err := quota.StampTree(ctx, dir, 3009, quota.WalkOptions{
			InodesPerSecond: rate,
			ResumeAfterPath: resumeAfter,
		})
		cancel()
		if res.Completed {
			completed = true
			break
		}
		if err == nil {
			t.Fatalf("call %d: not completed but returned no error", calls)
		}
		if quota.CompareWalkOrder(res.Cursor, resumeAfter) < 0 {
			t.Fatalf("call %d: Cursor=%q regressed below the resume mark %q it started from",
				calls, res.Cursor, resumeAfter)
		}
		resumeAfter = res.Cursor
		cursors = append(cursors, resumeAfter)
	}
	if !completed {
		t.Fatalf("walk did not complete within %d calls (stuck at ResumeAfterPath=%q); "+
			"resume must make forward progress every call", maxCalls, resumeAfter)
	}
	t.Logf("completed after %d calls; cursors were %q", calls, cursors)

	// Fixture adequacy, not the property under test: at least one cursor
	// must have landed inside a subdirectory, or no dN.txt was ever at risk
	// and a naive string comparison in the fast-forward would slip through.
	insideADir := false
	for _, c := range cursors {
		if filepath.Dir(c) != "." {
			insideADir = true
			break
		}
	}
	if !insideADir {
		t.Fatalf("no resume cursor landed inside a subdirectory (cursors %q); the "+
			"dN / dN.txt ordering trap was never armed, so this run does not "+
			"discriminate a component-wise comparison from a string one", cursors)
	}

	// The real assertion: every surviving pre-existing entry carries the
	// project. A stranded entry is one whose blocks would never be
	// accounted, so status.usedBytes would understate usage and enforcement could apply
	// bhard below true usage.
	if err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		got, gerr := quota.GetProjectID(p)
		if gerr != nil {
			return gerr
		}
		if got != 3009 {
			rel, _ := filepath.Rel(dir, p)
			t.Errorf("%s has project %d, want 3009 (the resume stranded it unstamped "+
				"across the mutation)", rel, got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A symlink pointing outside the tree must neither stamp the target nor abort the walk.
func TestStampTreeSkipsSymlinksAndDoesNotEscapeTree(t *testing.T) {
	mnt, dir := setupProject(t, 3006)
	populate(t, dir, 10)

	// A file outside the walked tree but on the same XFS filesystem,
	// carrying a different project so we can tell whether the walk touched
	// it through the symlink.
	outside := filepath.Join(mnt, "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := quota.SetProjectID(outside, 9999); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	res, err := quota.StampTree(context.Background(), dir, 3006, quota.WalkOptions{})
	if err != nil {
		t.Fatalf("StampTree: %v", err)
	}
	if !res.Completed {
		t.Error("walk with a symlink present should still complete")
	}

	got, err := quota.GetProjectID(outside)
	if err != nil {
		t.Fatal(err)
	}
	if got != 9999 {
		t.Errorf("symlink target outside the tree has project %d, want unchanged 9999 "+
			"(the walk followed the symlink and escaped the tree)", got)
	}
}

// TestStampTreeSkipsFIFOsAndSockets covers the ordinary non-regular contents of a
// legacy directory, neither of which may be opened: open(2) blocks on a FIFO with no
// writer, and returns ENXIO for a unix socket.
func TestStampTreeSkipsFIFOsAndSockets(t *testing.T) {
	mnt, dir := setupProject(t, 3007)
	_ = mnt
	populate(t, dir, 10)

	fifoPath := filepath.Join(dir, "d00", "a-fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	sockPath := filepath.Join(dir, "d00", "b-sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	// The listener exists only so the walk has a socket to encounter; it is
	// never accepted on, so a failing Close here cannot lose a connection.
	defer func() { _ = ln.Close() }()

	linkPath := filepath.Join(dir, "d00", "c-link")
	if err := os.Symlink(filepath.Join(dir, "d01", "f001"), linkPath); err != nil {
		t.Fatal(err)
	}

	type walkOutcome struct {
		res quota.WalkResult
		err error
	}
	outcome := make(chan walkOutcome, 1)
	go func() {
		res, err := quota.StampTree(context.Background(), dir, 3007, quota.WalkOptions{})
		outcome <- walkOutcome{res, err}
	}()

	select {
	case o := <-outcome:
		if o.err != nil {
			t.Fatalf("StampTree: %v", o.err)
		}
		if !o.res.Completed {
			t.Error("walk with a FIFO, socket, and symlink present should still complete")
		}
	case <-time.After(15 * time.Second):
		// Don't join the walk: a blocking FIFO open cannot be interrupted here.
		t.Fatal("StampTree did not complete within 15s: it is blocked opening the FIFO")
	}

	// Every regular file must still have been stamped; the walk must not
	// have short-circuited before reaching them.
	got, err := quota.GetProjectID(filepath.Join(dir, "d01", "f001"))
	if err != nil {
		t.Fatal(err)
	}
	if got != 3007 {
		t.Errorf("regular file has project %d, want 3007 (walk stopped short of stamping it)", got)
	}
}
