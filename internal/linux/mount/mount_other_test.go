// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package mount_test

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/mount"
)

// The wrong implementation this catches is a non-Linux stub that returns
// a mounter whose methods are no-ops. A node agent built for the wrong
// platform must fail at startup, where the message names the platform
// problem — not at the first NodePublishVolume, where it looks like a
// mount failure.
func TestNewMounterFailsOffLinux(t *testing.T) {
	m, err := mount.NewMounter()
	if err == nil {
		t.Fatal("NewMounter succeeded off Linux")
	}
	if m != nil {
		t.Fatalf("NewMounter returned a mounter (%T) along with its error", m)
	}
}
