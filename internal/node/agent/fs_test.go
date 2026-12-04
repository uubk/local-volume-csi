// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

// The fake is the seam every other test in this package depends on, so it
// gets its own test: a fake that silently ignores its configured error
// would make every downstream failure test pass for the wrong reason.
func TestFakeFilesystemReturnsConfiguredError(t *testing.T) {
	fs := &fakeFilesystem{
		results: map[string]fakeResult{
			"/broken": {err: quota.ErrNotXFS},
		},
	}

	_, err := fs.Inspect("/broken")
	if !errors.Is(err, quota.ErrNotXFS) {
		t.Fatalf("Inspect(/broken) error = %v, want ErrNotXFS", err)
	}
}

func TestFakeFilesystemReturnsConfiguredFacts(t *testing.T) {
	want := PoolFacts{
		FilesystemID: 0x801,
		TotalBytes:   512 << 30,
		AvailBytes:   256 << 30,
		TotalInodes:  268435456,
		MaxInodes:    268435456,
		FreeInodes:   268000000,
	}
	fs := &fakeFilesystem{
		results: map[string]fakeResult{"/opt/local-volume": {facts: want}},
	}

	got, err := fs.Inspect("/opt/local-volume")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if *got != want {
		t.Errorf("Inspect = %+v, want %+v", *got, want)
	}
}

// An unconfigured path must fail loudly rather than return a zero value.
// A zero-valued PoolFacts is indistinguishable from a genuinely empty
// filesystem, which would let a test assert on numbers no code produced.
func TestFakeFilesystemUnknownPathIsAnError(t *testing.T) {
	fs := &fakeFilesystem{}

	if _, err := fs.Inspect("/never-configured"); err == nil {
		t.Fatal("Inspect on an unconfigured path returned nil error, want failure")
	}
}
