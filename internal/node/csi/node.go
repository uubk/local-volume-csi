// SPDX-License-Identifier: Apache-2.0

// Package csi implements the CSI Node service used by kubelet.
package csi

import (
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/internal/linux/mount"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/node/hostroot"
)

// Defaults for Node's knobs, exported so cmd/node-agent can state them in
// a flag's help text rather than duplicating the number.
const (
	// DefaultExpandTimeout caps NodeExpandVolume's convergence wait when
	// the caller supplied no deadline of its own. kubelet always sets
	// one, so this exists for callers that do not — the same role
	// csi.DefaultProvisionTimeout plays on the other side.
	DefaultExpandTimeout = 60 * time.Second

	// DefaultPollInterval is how often a convergence wait re-reads the
	// CR. It reads through the manager's cache, so this is a local map
	// lookup rather than an API call.
	DefaultPollInterval = 100 * time.Millisecond

	// targetDirMode is the mode of the directory kubelet's target path
	// names, before anything is mounted over it.
	targetDirMode = 0o750

	// maxUnmountAttempts bounds NodeUnpublishVolume's unmount loop.
	maxUnmountAttempts = 10
)

// Node is the CSI Node service.
type Node struct {
	csispec.UnimplementedNodeServer

	// Client is the manager's cached client. LocalVolume and
	// LocalVolumePool reads go through it because kubelet calls
	// NodeGetVolumeStats once per volume per minute per node, and a
	// quorum read on that path would cost one etcd round trip per volume
	// per minute for data the cache already holds.
	Client client.Client

	// APIReader is uncached and is used for exactly one thing: reading
	// this node's own Node object during identity resolution. The
	// manager's Node cache is field-restricted to this node, and the
	// agent's own reconcilers take the same uncached path for the same
	// reason (agent.VolumeReconciler.nodeContext).
	APIReader client.Reader

	Mounter mount.Mounter

	// FS is the quota half of a volume, shared with the agent's
	// reconciler rather than reimplemented: one ReadUsage, not two.
	FS agent.VolumeFilesystem

	NodeName string

	// HostRoot is where the host's root filesystem is mounted in this
	// process's mount namespace: "/host" in the chart's DaemonSet, "" or "/"
	// on the host itself. The bind-mount source and the quota reads resolve
	// the API's host paths under it. See internal/node/hostroot.
	HostRoot string

	ExpandTimeout time.Duration
	PollInterval  time.Duration
}

// hostPath maps a pool or volume path from the API to where this process
// can reach it.
func (n *Node) hostPath(apiPath string) string {
	return hostroot.Resolve(n.HostRoot, apiPath)
}

func (n *Node) expandTimeout() time.Duration {
	if n.ExpandTimeout > 0 {
		return n.ExpandTimeout
	}
	return DefaultExpandTimeout
}

func (n *Node) pollInterval() time.Duration {
	if n.PollInterval > 0 {
		return n.PollInterval
	}
	return DefaultPollInterval
}
