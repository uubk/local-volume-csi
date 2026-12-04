// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

// Supported reports whether this build can perform quota operations.
func Supported() error { return nil }
