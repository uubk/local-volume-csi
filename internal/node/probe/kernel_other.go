// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package probe

import (
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

// Collect inspects the running node; it needs Linux.
func Collect(Options) (*preflight.NodeReport, error) {
	return nil, quota.Supported()
}
