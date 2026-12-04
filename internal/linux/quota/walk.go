// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// WalkOptions tunes a stamping walk.
type WalkOptions struct {
	// InodesPerSecond throttles the walk. Zero means unthrottled.
	// Adoption competes with the running workload for IOPS.
	InodesPerSecond int

	// ResumeAfterPath is the last entry a previous call fully handled, relative to
	// root; the walk fast-forwards past every entry ordered at or before it. Empty
	// means start from the beginning.
	ResumeAfterPath string
}

// WalkResult reports progress. On interruption, Cursor is the resume value; neither
// counter is, since both are per-call and a path cursor has no numeric equivalent.
type WalkResult struct {
	// InodesStamped counts entries this call actually stamped, excluding ones
	// fast-forwarded past and every non-regular, non-directory entry. Per-call, not a
	// cumulative position — do not use it to resume a walk.
	InodesStamped uint64

	// InodesVisited is a per-call count of entries traversed, including
	// ones fast-forwarded past and ones skipped as non-regular. It is
	// for progress reporting only. It is NOT the resume value -- see
	// Cursor.
	InodesVisited uint64

	// Cursor is the last entry this call fully handled, relative to root: stamped,
	// skipped as non-regular, or fast-forwarded past. It is initialised to
	// ResumeAfterPath, so a call cancelled before handling anything returns what it was
	// given rather than an empty string, which would restart the walk from the beginning.
	Cursor string

	Completed bool
}

// StampTree assigns a project ID to every file and directory under root, in
// filepath.WalkDir's order, without leaving root.
//
// A workload keeps writing to the tree while it is walked, so nothing a directory
// listing said about an entry still holds when the entry is opened. Every entry is
// therefore resolved from a descriptor on root by a lookup that refuses symlinks and
// mounts in every component, and stamped through the descriptor whose type was
// checked. At most three descriptors are open at once, whatever the tree's depth.
//
// An entry that is gone or no longer reachable is skipped. Anything created in its
// place lies in a directory that is already stamped and inherits the project. The
// root is the exception: its disappearance means the volume's data is gone.
func StampTree(ctx context.Context, root string, id uint32, opts WalkOptions) (WalkResult, error) {
	w := &treeWalk{
		root:        root,
		id:          id,
		resumeAfter: opts.ResumeAfterPath,
		res:         WalkResult{Cursor: opts.ResumeAfterPath},
	}

	if opts.InodesPerSecond > 0 {
		interval := time.Second / time.Duration(opts.InodesPerSecond)
		if interval <= 0 {
			// InodesPerSecond so large that Second/N truncates to 0.
			// time.NewTicker(0) panics; treat this as "as fast as possible"
			// instead of refusing to walk at all.
			interval = time.Nanosecond
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		w.limiter = t.C
	}

	dir, err := os.OpenFile(root, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return w.res, fmt.Errorf("walk %s: %w", root, err)
	}
	// Read-only, as every descriptor in this file: no Close here can lose data.
	defer func() { _ = dir.Close() }()
	w.dir = dir

	if err := w.visit(ctx, ".", true); err != nil {
		return w.res, err
	}
	// The descriptor outlives the directory, so walking one that has since been
	// removed or replaced finds an empty tree and no error.
	if err := w.checkRoot(); err != nil {
		return w.res, err
	}
	w.res.Completed = true
	return w.res, nil
}

// treeWalk is one StampTree call.
type treeWalk struct {
	root        string
	dir         *os.File // root itself; every lookup starts here
	id          uint32
	resumeAfter string
	limiter     <-chan time.Time
	res         WalkResult
}

// errNotWalkable means an entry is not there to be stamped: it vanished, it is
// neither a file nor a directory, or reaching it now crosses a symlink or a mount.
var errNotWalkable = errors.New("not a file or directory of this tree")

// visit handles the entry at rel and then, for a directory, everything below it.
// listedAsDir is what the parent's listing said. It is trusted only while
// fast-forwarding, where a wrong answer costs a skip the cursor already implies.
func (w *treeWalk) visit(ctx context.Context, rel string, listedAsDir bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.res.InodesVisited++

	// Fast-forward. An entry at or before the mark is never stamped again, but a
	// directory there may hold entries ordered after it.
	handled := w.resumeAfter != "" && CompareWalkOrder(rel, w.resumeAfter) <= 0
	if handled && !listedAsDir {
		return nil
	}
	if !handled && w.limiter != nil {
		select {
		case <-w.limiter:
		case <-ctx.Done():
			// Cancelled waiting for a throttle slot: this entry was
			// never stamped, so the cursor must NOT advance past it.
			return ctx.Err()
		}
	}

	children, err := w.handle(ctx, rel, handled)
	if errors.Is(err, errNotWalkable) {
		w.advance(rel)
		return nil
	}
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := w.visit(ctx, filepath.Join(rel, child.Name()), child.IsDir()); err != nil {
			return err
		}
	}
	return nil
}

// handle stamps the entry at rel, unless an earlier call already did, and returns
// its children if it is a directory. The entry's descriptor is closed on return,
// before any child is opened. The directory is listed after it is stamped, so an
// entry missing from the listing was created late enough to inherit.
func (w *treeWalk) handle(ctx context.Context, rel string, handled bool) ([]fs.DirEntry, error) {
	path := filepath.Join(w.root, rel)

	if rel == "." {
		// Throttling can put any amount of time between opening the root and here.
		if err := w.checkRoot(); err != nil {
			return nil, err
		}
	}
	f, isDir, err := w.openBeneath(ctx, rel)
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if !handled {
		if err := setProjectID(f, isDir, w.id); err != nil {
			return nil, fmt.Errorf("stamp %s: %w", path, err)
		}
		w.res.InodesStamped++
		w.advance(rel)
	}
	if !isDir {
		return nil, nil
	}

	children, err := f.ReadDir(-1)
	if err != nil {
		// getdents fails with ENOENT on a directory removed since it was opened.
		if rel != "." && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("walk %s: %w", path, err)
	}
	// filepath.WalkDir's order, which CompareWalkOrder and so the cursor rely on.
	slices.SortFunc(children, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return children, nil
}

// advance moves the cursor to rel, never backwards: a directory that vanishes while
// the walk fast-forwards through it is ordered before the mark.
func (w *treeWalk) advance(rel string) {
	if w.res.Cursor == "" || CompareWalkOrder(rel, w.res.Cursor) > 0 {
		w.res.Cursor = rel
	}
}

// checkRoot fails if the root path no longer names the directory being walked.
func (w *treeWalk) checkRoot() error {
	now, err := os.Lstat(w.root)
	if err != nil {
		return fmt.Errorf("walk %s: %w", w.root, err)
	}
	opened, err := w.dir.Stat()
	if err != nil {
		return fmt.Errorf("walk %s: %w", w.root, err)
	}
	if !os.SameFile(now, opened) {
		return fmt.Errorf("walk %s: the directory was replaced while it was being walked", w.root)
	}
	return nil
}

// openBeneath opens the file or directory at rel for the ioctl and for listing, or
// returns errNotWalkable.
//
// It takes two opens. The first, O_PATH, pins the inode and runs none of its open
// code, so finding a FIFO or a device node there has no effect on it. Only once the
// type is known is that same inode reopened, through /proc/self/fd, with a
// descriptor that can be read and takes an ioctl.
func (w *treeWalk) openBeneath(ctx context.Context, rel string) (f *os.File, isDir bool, err error) {
	pin, err := ignoringEINTR(func() (int, error) {
		return unix.Openat2(int(w.dir.Fd()), rel, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
		})
	})
	switch {
	case err == nil:
	case rel == ".":
		return nil, false, err
	case errors.Is(err, unix.ENOENT), // gone
		errors.Is(err, unix.ENOTDIR), // an ancestor is no longer a directory
		errors.Is(err, unix.ELOOP),   // an ancestor is now a symlink
		errors.Is(err, unix.EXDEV):   // it, or an ancestor, is a mount point
		return nil, false, errNotWalkable
	default:
		return nil, false, err
	}
	defer func() { _ = unix.Close(pin) }()

	var stat unix.Stat_t
	if err := unix.Fstat(pin, &stat); err != nil {
		return nil, false, err
	}
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		isDir = true
	case unix.S_IFREG:
	default:
		return nil, false, errNotWalkable
	}

	fd, err := reopen(ctx, pin)
	if err != nil {
		return nil, false, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(w.root, rel)), isDir, nil
}

// leasePoll is how often reopen retries a file whose lease is being broken.
const leasePoll = 10 * time.Millisecond

// reopen returns a readable descriptor for the inode an O_PATH descriptor pins.
//
// A workload holding a write lease on the file (fcntl F_SETLEASE) would keep a
// blocking open waiting up to /proc/sys/fs/lease-break-time. O_NONBLOCK starts the
// same lease break and returns EAGAIN, so the wait happens here, where ctx ends it.
func reopen(ctx context.Context, pin int) (int, error) {
	link := fmt.Sprintf("/proc/self/fd/%d", pin)
	for {
		fd, err := ignoringEINTR(func() (int, error) {
			return unix.Open(link, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		})
		if !errors.Is(err, unix.EAGAIN) {
			return fd, err
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(leasePoll):
		}
	}
}

// ignoringEINTR retries an open the Go runtime's preemption signals interrupted.
func ignoringEINTR(open func() (int, error)) (int, error) {
	for {
		fd, err := open()
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}
