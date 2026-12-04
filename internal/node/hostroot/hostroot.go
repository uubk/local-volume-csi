// SPDX-License-Identifier: Apache-2.0

// Package hostroot maps the paths recorded on LocalVolumePool and LocalVolume
// objects, which are paths on the node's host filesystem, to where the node
// agent can reach them.
//
// The agent runs in a container that mounts the host's root filesystem at one
// directory (the chart uses /host) with mount propagation from the host, so
// every pool path works without the chart knowing it in advance and a
// filesystem mounted on the host after the agent started is visible too. The
// API keeps host paths: they are what an operator sees on the node, what
// /etc/projects must name for xfs_quota, and what the .meta descriptors record.
// Only the calls that touch the kernel go through Resolve.
package hostroot

import (
	"fmt"
	"path/filepath"
)

// Default is the root to use when the agent runs directly on the host, and
// the value under which Resolve returns every path unchanged.
const Default = "/"

// Validate rejects a root that is not an absolute path. An empty root is
// accepted and means Default, so a zero-value reconciler behaves as before.
func Validate(root string) error {
	if root == "" {
		return nil
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("host root %q must be an absolute path", root)
	}
	return nil
}

// Resolve returns where hostPath, an absolute path on the host, is reachable
// from inside the agent: hostPath itself when root is "/" or empty, and root
// joined with hostPath otherwise. The result is cleaned, so a root with a
// trailing slash and a hostPath with a leading one join into one separator.
func Resolve(root, hostPath string) string {
	if root == "" || filepath.Clean(root) == Default {
		return hostPath
	}
	return filepath.Join(root, hostPath)
}
