// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package mount

import "errors"

// NewMounter fails at startup on systems without Linux bind mounts.
func NewMounter() (Mounter, error) {
	return nil, errors.New("bind mounts require Linux")
}
