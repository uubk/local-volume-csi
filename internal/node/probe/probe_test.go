// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

type fakeDir struct {
	mode     os.FileMode
	uid, gid uint32
}

type fakeKernel struct {
	release string
	quota   map[string]*quota.Status // by resolved path; absent means NotXFS
	dirs    map[string]fakeDir       // by resolved path; absent means missing
	probed  []string
}

func (k *fakeKernel) Release() (string, error) { return k.release, nil }

func (k *fakeKernel) Probe(p string) (*quota.Status, error) {
	k.probed = append(k.probed, p)
	st, ok := k.quota[p]
	if !ok {
		return nil, &quota.UnsupportedError{Path: p, Reason: quota.ReasonNotXFS, Remedy: "use XFS at " + p}
	}
	return st, nil
}

func (k *fakeKernel) Stat(p string) (os.FileInfo, uint32, uint32, error) {
	d, ok := k.dirs[p]
	if !ok {
		return nil, 0, 0, &fs.PathError{Op: "stat", Path: p, Err: os.ErrNotExist}
	}
	return fakeInfo{d.mode}, d.uid, d.gid, nil
}

type fakeInfo struct{ mode os.FileMode }

func (f fakeInfo) Name() string       { return "x" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() os.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

const mountinfo = `21 1 8:1 / / rw - ext4 /dev/sda1 rw
25 21 8:16 / /srv/a rw - xfs /dev/sdb rw,prjquota
26 21 8:32 / /srv/b rw - xfs /dev/sdc rw,pqnoenforce
27 21 8:48 / /srv/c rw - xfs /dev/sdd rw
28 21 8:64 / /srv/d rw - xfs /dev/sde rw,prjquota
29 21 8:80 / /var rw - xfs /dev/sdf rw,prjquota
`

func writeMountInfo(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(p, []byte(mountinfo), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCollect(t *testing.T) {
	on := &quota.Status{IsXFS: true, AccountingEnabled: true, EnforcementEnabled: true}
	k := &fakeKernel{
		release: "6.8.0-45-generic",
		quota: map[string]*quota.Status{
			"/host/srv/a":         on,
			"/host/srv/b":         {IsXFS: true, AccountingEnabled: true},
			"/host/srv/c":         {IsXFS: true},
			"/host/srv/d":         on,
			"/host/var":           on,
			"/host/srv/a/default": {IsXFS: true, AccountingEnabled: true, EnforcementEnabled: true, Mode: os.ModeDir | 0o755},
			"/host/srv/d/default": {IsXFS: true, AccountingEnabled: true, EnforcementEnabled: true, Mode: os.ModeDir | 0o700},
		},
		dirs: map[string]fakeDir{
			"/host/srv/a/default": {mode: os.ModeDir | 0o755},
			"/host/srv/d/default": {mode: os.ModeDir | 0o700},
		},
	}
	report, err := collect(k, Options{
		NodeName: "n1", HostRoot: "/host", MountInfo: writeMountInfo(t),
		PoolPaths: []string{"/srv/a/default", "/srv/d/default", "/srv/b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Node != "n1" || !report.Kernel.Supported {
		t.Errorf("node/kernel = %q %+v", report.Node, report.Kernel)
	}

	got := map[string]preflight.Filesystem{}
	for _, f := range report.Filesystems {
		got[f.MountPoint] = f
	}
	if f := got["/"]; f.Verdict != quota.ReasonNotXFS || f.Suggestion != nil || len(f.Holds) == 0 {
		t.Errorf("/ = %+v, want NotXFS, no suggestion, holding the node's paths", f)
	}
	if f := got["/srv/a"]; f.Verdict != preflight.VerdictUsable ||
		f.Suggestion == nil || f.Suggestion.State != quota.ReasonPoolPathInsecureMode ||
		f.Suggestion.Command != "chmod 0700 /srv/a/default && chown root:root /srv/a/default" {
		t.Errorf("/srv/a = %+v %+v", f, f.Suggestion)
	}
	if f := got["/srv/b"]; f.Verdict != quota.ReasonQuotaEnforcementDisabled ||
		!strings.Contains(f.Remedy, "enable -p' /srv/b ") || strings.Contains(f.Remedy, "/host") ||
		f.Suggestion == nil || f.Suggestion.State != preflight.SuggestionMissing ||
		f.Suggestion.Command != "install -d -o root -g root -m 0700 /srv/b/default" {
		t.Errorf("/srv/b = %+v %+v", f, f.Suggestion)
	}
	if f := got["/srv/c"]; f.Verdict != quota.ReasonQuotaAccountingDisabled || f.Suggestion != nil {
		t.Errorf("/srv/c = %+v, want accounting disabled and no suggestion", f)
	}
	// Usable, but it holds the kubelet, the runtime and the logs.
	if f := got["/var"]; f.Verdict != preflight.VerdictUsable || f.Suggestion != nil ||
		!slices.Contains(f.Holds, "/var/lib/kubelet") {
		t.Errorf("/var = %+v %+v, want usable, holding the kubelet, no suggestion", f, f.Suggestion)
	}
	if f := got["/srv/d"]; f.Verdict != preflight.VerdictUsable || f.Suggestion.State != preflight.SuggestionReady || f.Suggestion.Command != "" {
		t.Errorf("/srv/d = %+v %+v", f, f.Suggestion)
	}

	wantPools := []preflight.PoolPath{
		{Path: "/srv/a/default", Verdict: quota.ReasonPoolPathInsecureMode},
		{Path: "/srv/d/default", Verdict: preflight.VerdictUsable},
		// /srv/b is a mount point, mode 0, enforcement off: enforcement is
		// reported first, as the agent does.
		{Path: "/srv/b", Verdict: quota.ReasonQuotaEnforcementDisabled},
	}
	for i, want := range wantPools {
		pp := report.PoolPaths[i]
		if pp.Path != want.Path || pp.Verdict != want.Verdict || strings.Contains(pp.Remedy, "/host/") {
			t.Errorf("pool %d = %+v, want %s %s with a host-path remedy", i, pp, want.Path, want.Verdict)
		}
	}
}

func TestCollectOldKernelDoesNotProbe(t *testing.T) {
	k := &fakeKernel{release: "5.10.0"}
	report, err := collect(k, Options{HostRoot: "/host", MountInfo: writeMountInfo(t), PoolPaths: []string{"/srv/a"}})
	if err != nil {
		t.Fatal(err)
	}
	if report.Kernel.Supported {
		t.Error("5.10 reported as supported")
	}
	// quotactl_fd does not exist before 5.14; its ENOSYS would read as
	// "accounting off" and send the operator to remount a healthy disk.
	if len(k.probed) != 0 {
		t.Errorf("probed %v on an unsupported kernel", k.probed)
	}
	for _, f := range report.Filesystems {
		if f.FSType == "xfs" && f.Verdict != preflight.VerdictKernelTooOld {
			t.Errorf("%s = %s, want KernelTooOld", f.MountPoint, f.Verdict)
		}
	}
	if report.PoolPaths[0].Verdict != preflight.VerdictKernelTooOld {
		t.Errorf("pool = %+v", report.PoolPaths[0])
	}
}

func TestCollectUnreadableMountInfo(t *testing.T) {
	_, err := collect(&fakeKernel{release: "6.1"}, Options{MountInfo: filepath.Join(t.TempDir(), "nope")})
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v, want not-exist", err)
	}
}
