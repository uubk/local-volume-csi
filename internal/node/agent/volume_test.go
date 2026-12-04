// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"testing"
)

func TestFakeVolumeFilesystemRecordsStamps(t *testing.T) {
	fs := newFakeVolumeFilesystem()

	if err := fs.Stamp("/opt/local-volume/pvc-1", 74213); err != nil {
		t.Fatalf("Stamp: %v", err)
	}
	got, err := fs.VerifyStamp("/opt/local-volume/pvc-1")
	if err != nil {
		t.Fatalf("VerifyStamp: %v", err)
	}
	if got != 74213 {
		t.Errorf("VerifyStamp = %d, want 74213", got)
	}
}

func TestFakeVolumeFilesystemVerifyUnstampedIsZero(t *testing.T) {
	fs := newFakeVolumeFilesystem()

	got, err := fs.VerifyStamp("/opt/local-volume/never-stamped")
	if err != nil {
		t.Fatalf("VerifyStamp: %v", err)
	}
	if got != 0 {
		t.Errorf("VerifyStamp on an unstamped directory = %d, want 0", got)
	}
}

func TestFakeVolumeFilesystemReturnsConfiguredError(t *testing.T) {
	sentinel := errors.New("stamp refused")
	fs := newFakeVolumeFilesystem()
	fs.stampErr = sentinel

	if err := fs.Stamp("/opt/local-volume/pvc-1", 74213); !errors.Is(err, sentinel) {
		t.Errorf("Stamp error = %v, want the configured sentinel", err)
	}
}

// Injecting a limits error must not interfere with usage reads.
func TestFakeVolumeFilesystemLimitsErrAppliesOnlyToApplyLimits(t *testing.T) {
	sentinel := errors.New("limits refused")
	fs := newFakeVolumeFilesystem()
	fs.limitsErr = sentinel

	// A stamped project has a quota record, so there is usage to read.
	if err := fs.Stamp("/opt/local-volume/pvc-1", 74213); err != nil {
		t.Fatalf("Stamp: %v", err)
	}
	if err := fs.ApplyLimits("/opt/local-volume", 74213, 10<<30, 2621440); !errors.Is(err, sentinel) {
		t.Errorf("ApplyLimits error = %v, want the configured sentinel", err)
	}
	if _, err := fs.ReadUsage("/opt/local-volume", 74213); err != nil {
		t.Errorf("ReadUsage error = %v, want nil — limitsErr must not apply to ReadUsage", err)
	}
}

func TestFakeVolumeFilesystemRecordsLimits(t *testing.T) {
	fs := newFakeVolumeFilesystem()

	if err := fs.ApplyLimits("/opt/local-volume", 74213, 10<<30, 2621440); err != nil {
		t.Fatalf("ApplyLimits: %v", err)
	}
	usage, err := fs.ReadUsage("/opt/local-volume", 74213)
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}
	if usage.BlockLimit != 10<<30 || usage.InodeLimit != 2621440 {
		t.Errorf("usage = %+v, want the limits just applied", *usage)
	}
}
