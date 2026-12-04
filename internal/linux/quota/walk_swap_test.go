// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

// The tenant's pod keeps running while its volume is walked, so every test here
// changes an entry AFTER the walk has listed it: a fixture that is already a
// symlink or a FIFO when the walk starts is caught by the listing alone and says
// nothing about the window between listing and opening.

const (
	swapProject = 3101 // what the walk stamps
	outsideID   = 9999 // what everything outside the volume carries

	// swapRate leaves 20 ms per entry, so the swapLead entries between the one the
	// tests wait for and the one they swap are worth about 400 ms.
	swapRate = 50
	swapLead = 20
)

// outsideTree builds a directory beside the volume, on the same filesystem, whose
// entries all carry outsideID.
func outsideTree(t *testing.T, mnt string, names ...string) string {
	t.Helper()
	outside := filepath.Join(mnt, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(outside, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := quota.SetProjectID(filepath.Join(outside, name), outsideID); err != nil {
			t.Fatal(err)
		}
	}
	if err := quota.SetProjectID(outside, outsideID); err != nil {
		t.Fatal(err)
	}
	return outside
}

// requireOutsideUntouched fails if the walk stamped anything in outside.
func requireOutsideUntouched(t *testing.T, outside string) {
	t.Helper()
	err := filepath.Walk(outside, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		got, err := quota.GetProjectID(p)
		if err != nil {
			return err
		}
		if got != outsideID {
			t.Errorf("%s has project %d, want %d: the walk left the volume and stamped it", p, got, outsideID)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// leadFiles creates the swapLead entries ordered before whatever a test swaps.
func leadFiles(t *testing.T, dir string) {
	t.Helper()
	for i := range swapLead {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("a%03d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type walkOutcome struct {
	res quota.WalkResult
	err error
}

// walkAndSwap starts a throttled walk, waits until first is stamped -- by which
// time its directory has been listed -- runs swap, and returns the walk's outcome.
// swap returns where the final entry ordered before the swapped one now is; finding
// it stamped means the swap came too late to prove anything.
func walkAndSwap(t *testing.T, dir, first string, swap func() (last string)) walkOutcome {
	t.Helper()
	outcome := make(chan walkOutcome, 1)
	go func() {
		res, err := quota.StampTree(context.Background(), dir, swapProject,
			quota.WalkOptions{InodesPerSecond: swapRate})
		outcome <- walkOutcome{res, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		id, err := quota.GetProjectID(first)
		if err != nil {
			t.Fatal(err)
		}
		if id == swapProject {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was never stamped", first)
		}
		time.Sleep(time.Millisecond)
	}
	last := swap()
	if id, err := quota.GetProjectID(last); err != nil {
		t.Fatal(err)
	} else if id == swapProject {
		t.Fatalf("%s is already stamped: the walk outran the swap, so this run proves nothing", last)
	}

	select {
	case o := <-outcome:
		return o
	case <-time.After(15 * time.Second):
		// Not joined: an open(2) blocked on a FIFO cannot be interrupted from here.
		t.Fatal("StampTree did not return within 15s of the swap: it is blocked on the swapped entry")
		return walkOutcome{}
	}
}

func requireCompleted(t *testing.T, o walkOutcome, wantCursor string) {
	t.Helper()
	if o.err != nil {
		t.Fatalf("StampTree: %v; a tenant changing its own tree is not a fault", o.err)
	}
	if !o.res.Completed {
		t.Error("Completed = false, want true")
	}
	if o.res.Cursor != wantCursor {
		t.Errorf("Cursor = %q, want %q", o.res.Cursor, wantCursor)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStampTreeDoesNotFollowADirectorySwappedForASymlink(t *testing.T) {
	mnt, dir := rawProjectDir(t)
	outside := outsideTree(t, mnt, "f")
	leadFiles(t, dir)
	victim := filepath.Join(dir, "z")
	must(t, os.Mkdir(victim, 0o755))
	must(t, os.WriteFile(filepath.Join(victim, "f"), []byte("x"), 0o600))

	o := walkAndSwap(t, dir, filepath.Join(dir, "a000"), func() string {
		must(t, os.RemoveAll(victim))
		must(t, os.Symlink(outside, victim))
		return filepath.Join(dir, "a019")
	})

	requireCompleted(t, o, "z")
	requireOutsideUntouched(t, outside)
}

// The swapped component is not the last one: the walk is already inside m, holding
// its listing, when m itself becomes a symlink. O_NOFOLLOW alone guards only the
// final component.
func TestStampTreeDoesNotFollowASwappedIntermediateDirectory(t *testing.T) {
	mnt, dir := rawProjectDir(t)
	var names []string
	for i := range swapLead {
		names = append(names, fmt.Sprintf("a%03d", i))
	}
	outside := outsideTree(t, mnt, append(names, "z")...)
	m := filepath.Join(dir, "m")
	must(t, os.Mkdir(m, 0o755))
	leadFiles(t, m)
	must(t, os.WriteFile(filepath.Join(m, "z"), []byte("x"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "n"), []byte("x"), 0o600))

	moved := filepath.Join(dir, "m.moved")
	o := walkAndSwap(t, dir, filepath.Join(m, "a000"), func() string {
		must(t, os.Rename(m, moved))
		must(t, os.Symlink(outside, m))
		return filepath.Join(moved, "a019")
	})

	requireCompleted(t, o, "n")
	requireOutsideUntouched(t, outside)
}

func TestStampTreeDoesNotBlockOnAFileSwappedForAFIFO(t *testing.T) {
	_, dir := rawProjectDir(t)
	leadFiles(t, dir)
	victim := filepath.Join(dir, "z")
	must(t, os.WriteFile(victim, []byte("x"), 0o600))

	o := walkAndSwap(t, dir, filepath.Join(dir, "a000"), func() string {
		must(t, os.Remove(victim))
		must(t, unix.Mkfifo(victim, 0o600))
		return filepath.Join(dir, "a019")
	})

	requireCompleted(t, o, "z")
}

// Opening a FIFO for reading releases a writer blocked on it, and opening a device
// node can do anything at all, so a swapped-in special file must not be opened even
// with O_NONBLOCK.
func TestStampTreeDoesNotOpenAFileSwappedForAFIFO(t *testing.T) {
	_, dir := rawProjectDir(t)
	leadFiles(t, dir)
	victim := filepath.Join(dir, "z")
	must(t, os.WriteFile(victim, []byte("x"), 0o600))

	writer := make(chan error, 1)
	o := walkAndSwap(t, dir, filepath.Join(dir, "a000"), func() string {
		must(t, os.Remove(victim))
		must(t, unix.Mkfifo(victim, 0o600))
		go func() {
			fd, err := unix.Open(victim, unix.O_WRONLY|unix.O_CLOEXEC, 0)
			if err == nil {
				err = unix.Close(fd)
			}
			writer <- err
		}()
		return filepath.Join(dir, "a019")
	})
	requireCompleted(t, o, "z")

	select {
	case err := <-writer:
		t.Errorf("the FIFO's writer was released (err=%v): the walk opened the FIFO", err)
	case <-time.After(200 * time.Millisecond):
		// Release it, so the goroutine does not outlive the test.
		fd, err := unix.Open(victim, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		must(t, err)
		must(t, <-writer)
		must(t, unix.Close(fd))
	}
}

// A mount inside the volume is another filesystem, or another part of this one,
// and neither is the volume's.
func TestStampTreeDoesNotCrossAMount(t *testing.T) {
	mnt, dir := rawProjectDir(t)
	outside := outsideTree(t, mnt, "f")
	mountPoint := filepath.Join(dir, "m")
	must(t, os.Mkdir(mountPoint, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "n"), []byte("x"), 0o600))
	must(t, unix.Mount(outside, mountPoint, "", unix.MS_BIND, ""))
	t.Cleanup(func() {
		if err := unix.Unmount(mountPoint, 0); err != nil {
			t.Errorf("unmounting %s: %v", mountPoint, err)
		}
	})

	res, err := quota.StampTree(context.Background(), dir, swapProject, quota.WalkOptions{})
	requireCompleted(t, walkOutcome{res, err}, "n")
	requireOutsideUntouched(t, outside)
}

// A write lease makes a blocking open(2) wait up to /proc/sys/fs/lease-break-time
// (45 s by default) for the holder, far past any slice budget.
func TestStampTreeIsNotHeldByAWriteLease(t *testing.T) {
	_, dir := rawProjectDir(t)
	must(t, os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o600))
	leased := filepath.Join(dir, "z")
	f, err := os.OpenFile(leased, os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)
	defer func() { _ = f.Close() }()
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Fatalf("taking the write lease: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := quota.StampTree(ctx, dir, swapProject, quota.WalkOptions{})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("a slice with a 300ms budget took %v: it waited for the lease holder", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the budget expiring", err)
	}
	if res.Cursor != "a" {
		t.Errorf("Cursor = %q, want %q: the leased file was not stamped", res.Cursor, "a")
	}

	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_UNLCK); err != nil {
		t.Fatalf("releasing the lease: %v", err)
	}
	res, err = quota.StampTree(context.Background(), dir, swapProject,
		quota.WalkOptions{ResumeAfterPath: res.Cursor})
	requireCompleted(t, walkOutcome{res, err}, "z")
	if id, err := quota.GetProjectID(leased); err != nil || id != swapProject {
		t.Errorf("leased file has project %d (err=%v), want %d", id, err, swapProject)
	}
}

// Depth is the tenant's choice, so it must not cost descriptors.
func TestStampTreeHoldsABoundedNumberOfDescriptors(t *testing.T) {
	_, dir := rawProjectDir(t)
	const depth = 500
	deepest := filepath.Join(dir, strings.Repeat("d/", depth))
	must(t, os.MkdirAll(deepest, 0o755))

	open, err := os.ReadDir("/proc/self/fd")
	must(t, err)
	var before unix.Rlimit
	must(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &before))
	// RLIMIT_NOFILE bounds the highest descriptor number, so leave room for gaps.
	lowered := unix.Rlimit{Cur: uint64(len(open)) + 64, Max: before.Max}
	must(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &lowered))
	res, err := quota.StampTree(context.Background(), dir, swapProject, quota.WalkOptions{})
	must(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &before))

	if err != nil {
		t.Fatalf("StampTree over a tree %d levels deep: %v", depth, err)
	}
	if want := uint64(depth + 1); res.InodesStamped != want {
		t.Errorf("InodesStamped = %d, want %d", res.InodesStamped, want)
	}
	if id, err := quota.GetProjectID(deepest); err != nil || id != swapProject {
		t.Errorf("deepest directory has project %d (err=%v), want %d", id, err, swapProject)
	}
}

// Reporting Completed for a root that is a symlink would mark a tree fully stamped
// that the walk never entered.
func TestStampTreeRefusesASymlinkedRoot(t *testing.T) {
	mnt, _ := rawProjectDir(t)
	outside := outsideTree(t, mnt, "f")
	link := filepath.Join(mnt, "link")
	must(t, os.Symlink(outside, link))

	res, err := quota.StampTree(context.Background(), link, swapProject, quota.WalkOptions{})
	if err == nil || res.Completed {
		t.Fatalf("StampTree(symlink) = %+v, %v; want an error and an incomplete walk", res, err)
	}
	requireOutsideUntouched(t, outside)
}

// The walk holds the root open, so a root moved aside leaves it stamping a tree that
// is no longer the volume's, without one failing system call.
func TestStampTreeFaultsWhenTheRootIsReplaced(t *testing.T) {
	_, dir := rawProjectDir(t)
	leadFiles(t, dir)
	must(t, os.WriteFile(filepath.Join(dir, "z"), []byte("x"), 0o600))

	o := walkAndSwap(t, dir, filepath.Join(dir, "a000"), func() string {
		moved := dir + ".moved"
		must(t, os.Rename(dir, moved))
		must(t, os.Mkdir(dir, 0o755))
		return filepath.Join(moved, "a019")
	})

	if o.err == nil || o.res.Completed {
		t.Fatalf("StampTree = %+v, %v; want an error and an incomplete walk", o.res, o.err)
	}
}

func TestProjectIDAccessorsRefuseAnythingButAFileOrDirectory(t *testing.T) {
	mnt, _ := rawProjectDir(t)
	outside := outsideTree(t, mnt, "f")
	link := filepath.Join(mnt, "link")
	must(t, os.Symlink(outside, link))
	fifo := filepath.Join(mnt, "fifo")
	must(t, unix.Mkfifo(fifo, 0o600))

	for _, path := range []string{link, fifo} {
		done := make(chan [2]error, 1)
		go func() {
			_, getErr := quota.GetProjectID(path)
			done <- [2]error{getErr, quota.SetProjectID(path, swapProject)}
		}()
		select {
		case errs := <-done:
			if errs[0] == nil || errs[1] == nil {
				t.Errorf("%s: GetProjectID err = %v, SetProjectID err = %v; want both refused", path, errs[0], errs[1])
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: blocked in open(2)", path)
		}
	}
	requireOutsideUntouched(t, outside)
}
