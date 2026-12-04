// SPDX-License-Identifier: Apache-2.0

//go:build linux

package testutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Fill writes into dir until its filesystem cannot take one more file, anywhere. XFS
// allocates inodes in chunks, so running out of blocks alone still leaves room for
// empty files.
func Fill(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "fill"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // what did not fit is the point
	for _, size := range []int{1 << 20, 4 << 10} {
		for err == nil {
			_, err = f.Write(make([]byte, size))
			if err == nil && size < 1<<20 {
				err = f.Sync()
			}
		}
		if !errors.Is(err, unix.ENOSPC) {
			t.Fatalf("filling %s: %v", dir, err)
		}
		err = f.Sync()
	}
	for i := 0; ; i++ {
		empty, err := os.Create(filepath.Join(dir, fmt.Sprintf("fill-%d", i)))
		if errors.Is(err, unix.ENOSPC) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		_ = empty.Close() // never written to
	}
}
