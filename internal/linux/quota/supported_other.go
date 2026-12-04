// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package quota

import "errors"

// Supported reports whether this build can perform quota operations.
func Supported() error {
	return errors.New("XFS project quotas require Linux")
}
