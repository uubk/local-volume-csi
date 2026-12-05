// SPDX-License-Identifier: Apache-2.0

//go:build linux

package probe

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

// Collect inspects the running node.
func Collect(opts Options) (*preflight.NodeReport, error) {
	return collect(linuxKernel{}, opts)
}

type linuxKernel struct{}

func (linuxKernel) Release() (string, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", err
	}
	return unix.ByteSliceToString(u.Release[:]), nil
}

func (linuxKernel) Probe(path string) (*quota.Status, error) { return quota.Probe(path) }

func (linuxKernel) Stat(path string) (os.FileInfo, uint32, uint32, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, 0, 0, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return fi, st.Uid, st.Gid, nil
}
