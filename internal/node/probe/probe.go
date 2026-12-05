// SPDX-License-Identifier: Apache-2.0

// Package probe inspects a node before installation and builds the
// preflight.NodeReport that `node-agent probe` prints. It only reads: it
// creates no directory and changes no quota state.
package probe

import (
	"errors"
	"os"
	"strings"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/node/hostroot"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

// Options configures Collect.
type Options struct {
	NodeName string
	// HostRoot is where the host's root filesystem is mounted; see hostroot.
	HostRoot string
	// MountInfo is the host's mountinfo. In a pod with hostPID this is
	// /proc/1/mountinfo, the host init's view.
	MountInfo string
	// PoolPaths are host paths to check as LocalVolumePool roots.
	PoolPaths []string
}

// kernel is the seam to the running kernel, so the classification below can
// be tested without root.
type kernel interface {
	Release() (string, error)
	Probe(path string) (*quota.Status, error)
	Stat(path string) (os.FileInfo, uint32, uint32, error)
}

func collect(k kernel, opts Options) (*preflight.NodeReport, error) {
	release, err := k.Release()
	if err != nil {
		return nil, err
	}
	supported, err := preflight.KernelSupported(release)
	if err != nil {
		return nil, err
	}
	report := &preflight.NodeReport{
		Node:   opts.NodeName,
		Kernel: preflight.Kernel{Release: release, Supported: supported},
	}

	f, err := os.Open(opts.MountInfo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	mounts, err := preflight.ParseMountInfo(f)
	if err != nil {
		return nil, err
	}

	for _, m := range preflight.Candidates(mounts) {
		report.Filesystems = append(report.Filesystems, filesystem(k, opts.HostRoot, supported, mounts, m))
	}
	for _, p := range opts.PoolPaths {
		report.PoolPaths = append(report.PoolPaths, poolPath(k, opts.HostRoot, supported, p))
	}
	return report, nil
}

func filesystem(k kernel, root string, kernelOK bool, mounts []preflight.Mount, m preflight.Mount) preflight.Filesystem {
	fs := preflight.Filesystem{
		MountPoint: m.MountPoint,
		Source:     m.Source,
		FSType:     m.FSType,
		Device:     m.Device,
		Holds:      preflight.Holds(mounts, m.Device),
	}
	switch {
	case m.FSType != "xfs":
		fs.Verdict = quota.ReasonNotXFS
		fs.Remedy = "back pools with an XFS filesystem"
		return fs
	case !kernelOK:
		fs.Verdict = preflight.VerdictKernelTooOld
		fs.Remedy = "upgrade the kernel to " + preflight.MinKernel + " or newer"
		return fs
	}

	st, err := k.Probe(hostroot.Resolve(root, m.MountPoint))
	if err == nil {
		err = quota.CheckQuota(m.MountPoint, st)
	}
	fs.Verdict, fs.Remedy = verdict(err, root, m.MountPoint)
	// Enforcement can be switched on live, so the filesystem is still worth
	// a suggestion; accounting needs a remount first. A filesystem that holds
	// node infrastructure gets none: volumes there compete with the kubelet,
	// the container runtime and the logs for space no quota limits.
	if (fs.Verdict == preflight.VerdictUsable || fs.Verdict == quota.ReasonQuotaEnforcementDisabled) &&
		len(fs.Holds) == 0 {
		fs.Suggestion = suggest(k, root, preflight.SuggestedPoolPath(m.MountPoint))
	}
	return fs
}

func suggest(k kernel, root, p string) *preflight.Suggestion {
	s := &preflight.Suggestion{Path: p}
	fi, uid, gid, err := k.Stat(hostroot.Resolve(root, p))
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.State = preflight.SuggestionMissing
		s.Command = preflight.PreparePoolCommand(p)
	case err != nil:
		s.State = preflight.VerdictProbeFailed
	case !fi.IsDir():
		s.State = quota.ReasonPoolPathNotADirectory
	case quota.CheckPoolRootMode(p, fi.Mode(), uid, gid) != nil:
		s.State = quota.ReasonPoolPathInsecureMode
		s.Command = preflight.FixPoolModeCommand(p)
	default:
		s.State = preflight.SuggestionReady
	}
	return s
}

func poolPath(k kernel, root string, kernelOK bool, p string) preflight.PoolPath {
	pp := preflight.PoolPath{Path: p}
	if !kernelOK {
		pp.Verdict = preflight.VerdictKernelTooOld
		return pp
	}
	resolved := hostroot.Resolve(root, p)
	st, err := k.Probe(resolved)
	if err == nil {
		err = quota.CheckQuota(p, st)
	}
	if err == nil {
		err = quota.CheckPoolRootMode(resolved, st.Mode, st.UID, st.GID)
	}
	pp.Verdict, pp.Remedy = verdict(err, root, p)
	return pp
}

// verdict maps a quota error onto its reason and remedy. The remedy names
// the host path: quota names whatever path it was given, which under a
// mounted host root carries the root as a prefix.
func verdict(err error, root, hostPath string) (string, string) {
	if err == nil {
		return preflight.VerdictUsable, ""
	}
	var ue *quota.UnsupportedError
	if !errors.As(err, &ue) {
		return preflight.VerdictProbeFailed, err.Error()
	}
	resolved := hostroot.Resolve(root, hostPath)
	return ue.Reason, strings.ReplaceAll(ue.Remedy, resolved, hostPath)
}
