// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package agent

import "github.com/uubk/local-volume-csi/internal/linux/quota"

// NewPoolFilesystem always fails off Linux. The package still builds and
// tests there — that is the point of the interface — but no real agent can
// run without XFS project quotas.
func NewPoolFilesystem() (PoolFilesystem, error) {
	return nil, quota.Supported()
}
