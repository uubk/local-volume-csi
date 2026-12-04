// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFormatModeKeepsSetgid is the whole reason FormatMode exists.
func TestFormatModeKeepsSetgid(t *testing.T) {
	cases := []struct {
		name string
		mode os.FileMode
		want string
	}{
		{name: "the world-writable floor", mode: 0o777, want: "0777"},
		{name: "the group-restricted publish mode", mode: os.ModeSetgid | 0o770, want: "2770"},
		{name: "setgid alone is not lost", mode: os.ModeSetgid, want: "2000"},
		{name: "an unrelated mode is reported verbatim", mode: 0o755, want: "0755"},
		{name: "sticky and setuid survive too", mode: os.ModeSticky | os.ModeSetuid | 0o700, want: "5700"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatMode(tc.mode); got != tc.want {
				t.Fatalf("FormatMode(%v) = %q, want %q", tc.mode, got, tc.want)
			}
		})
	}
}

// TestIsPublishedModeKeysOnSetgid pins the chosen marker.
func TestIsPublishedModeKeysOnSetgid(t *testing.T) {
	cases := []struct {
		name string
		mode os.FileMode
		want bool
	}{
		{name: "the publish mode", mode: os.ModeSetgid | 0o770, want: true},
		{name: "the world-writable floor", mode: 0o777, want: false},
		{name: "0770 without setgid is NOT a publish", mode: 0o770, want: false},
		{name: "setgid on some other permission set still counts", mode: os.ModeSetgid | 0o700, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPublishedMode(tc.mode); got != tc.want {
				t.Fatalf("IsPublishedMode(%v) = %v, want %v", tc.mode, got, tc.want)
			}
		})
	}
}

// TestPublishModeUsesPresenceNotZero is the table, and the
// third row is the one that matters.
func TestPublishModeUsesPresenceNotZero(t *testing.T) {
	cases := []struct {
		name       string
		mountGroup int64
		present    bool
		wantMode   os.FileMode
		wantLabel  string
	}{
		{name: "no fsGroup falls to the floor", present: false, wantMode: 0o777, wantLabel: "0777"},
		{name: "an fsGroup narrows to 2770", mountGroup: 2000, present: true,
			wantMode: os.ModeSetgid | 0o770, wantLabel: "2770"},
		{name: "fsGroup 0 is a group, not an absence", mountGroup: 0, present: true,
			wantMode: os.ModeSetgid | 0o770, wantLabel: "2770"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, label := PublishMode(tc.mountGroup, tc.present)
			if mode != tc.wantMode {
				t.Fatalf("PublishMode mode = %v, want %v", mode, tc.wantMode)
			}
			if label != tc.wantLabel {
				t.Fatalf("PublishMode label = %q, want %q", label, tc.wantLabel)
			}
		})
	}
}

// TestApplyPublishModeSetsSetgidAndReadVolumeModeSeesIt covers the pair
// end to end without needing root: chowning to the process's OWN group
// is permitted for an unprivileged user, so this exercises the real
// chmod and the real stat. The real chown to a DIFFERENT group needs
// root and lives in the privileged suite.
func TestApplyPublishModeSetsSetgidAndReadVolumeModeSeesIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "volume")
	if err := CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}

	switch got, err := ReadVolumeMode(dir); {
	case err != nil:
		t.Fatalf("ReadVolumeMode: %v", err)
	case got != ModeWorldWritable:
		t.Fatalf("a freshly created directory reads %q, want %q", got, ModeWorldWritable)
	}

	label, err := ApplyPublishMode(dir, int64(os.Getgid()), true)
	if err != nil {
		t.Fatalf("ApplyPublishMode: %v", err)
	}
	if label != ModeGroupSetgid {
		t.Fatalf("ApplyPublishMode returned %q, want %q", label, ModeGroupSetgid)
	}

	got, err := ReadVolumeMode(dir)
	if err != nil {
		t.Fatalf("ReadVolumeMode after publish: %v", err)
	}
	if got != ModeGroupSetgid {
		t.Fatalf("ReadVolumeMode = %q after a group publish, want %q — the setgid bit "+
			"is what makes new files inherit the group, so losing it produces a "+
			"directory that looks restricted and behaves as though it is not", got, ModeGroupSetgid)
	}
}

// TestApplyPublishModeWithoutAGroupReturnsToTheFloor is the
// "the mode follows the current publish rather than being sticky".
func TestApplyPublishModeWithoutAGroupReturnsToTheFloor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "volume")
	if err := CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	if _, err := ApplyPublishMode(dir, int64(os.Getgid()), true); err != nil {
		t.Fatalf("ApplyPublishMode with a group: %v", err)
	}

	label, err := ApplyPublishMode(dir, 0, false)
	if err != nil {
		t.Fatalf("ApplyPublishMode without a group: %v", err)
	}
	if label != ModeWorldWritable {
		t.Fatalf("ApplyPublishMode returned %q, want %q", label, ModeWorldWritable)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if IsPublishedMode(info.Mode()) {
		t.Fatal("the setgid bit survived a publish with no fsGroup; the reconciler " +
			"would treat this directory as narrowed forever and stop repairing its mode")
	}
}

// Repeated creation must not clear setgid on an already published directory.
func TestCreateVolumeDirLeavesAPublishedSetgidDirectoryAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "volume")
	if err := CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	if _, err := ApplyPublishMode(dir, int64(os.Getgid()), true); err != nil {
		t.Fatalf("ApplyPublishMode: %v", err)
	}

	// The reconciler's next pass.
	if err := CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir over a published directory: %v", err)
	}

	got, err := ReadVolumeMode(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != ModeGroupSetgid {
		t.Fatalf("mode = %q after a reconcile over a published directory, want %q — "+
			"the 0777 assertion widened a group-restricted volume under a running "+
			"pod", got, ModeGroupSetgid)
	}
}
