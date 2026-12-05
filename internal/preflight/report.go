// SPDX-License-Identifier: Apache-2.0

// Package preflight holds what `node-agent probe` reports about a node before
// installation and the pure decisions behind it. The probe writes a NodeReport
// as JSON and lv-preflight reads it back, so these types are the contract
// between the two binaries, which a released lv-preflight may pair with a
// different image.
package preflight

// Verdicts for a Filesystem or PoolPath. A filesystem the kernel rejects
// carries the matching quota.Reason* string instead.
const (
	VerdictUsable       = "Usable"
	VerdictKernelTooOld = "KernelTooOld"
	VerdictProbeFailed  = "ProbeFailed"
)

// Suggestion states.
const (
	SuggestionMissing = "Missing"
	SuggestionReady   = "Ready"
)

// NodeReport is one node's probe result.
type NodeReport struct {
	Node   string `json:"node"`
	Kernel Kernel `json:"kernel"`
	// Filesystems lists every disk-backed filesystem mounted on the host,
	// once per device, at its shortest mount point.
	Filesystems []Filesystem `json:"filesystems"`
	// PoolPaths holds the paths the operator asked about with --pool-path,
	// checked exactly as the agent checks a LocalVolumePool.
	PoolPaths []PoolPath `json:"poolPaths,omitempty"`
}

// Kernel is the running kernel's release and whether it meets MinKernel.
type Kernel struct {
	Release   string `json:"release"`
	Supported bool   `json:"supported"`
}

// Filesystem is one mounted filesystem and whether it can back a pool.
type Filesystem struct {
	MountPoint string `json:"mountPoint"`
	Source     string `json:"source"`
	FSType     string `json:"fsType"`
	// Device is the mountinfo major:minor.
	Device  string `json:"device"`
	Verdict string `json:"verdict"`
	Remedy  string `json:"remedy,omitempty"`
	// Holds lists node infrastructure paths that live on this filesystem
	// (see InfrastructurePaths). A pool here shares space with them, and
	// their writes are not limited by any volume's quota.
	Holds []string `json:"holds,omitempty"`
	// Suggestion is set only on a filesystem that can back a pool, or can
	// after enabling enforcement, and holds no infrastructure path.
	Suggestion *Suggestion `json:"suggestion,omitempty"`
}

// Suggestion is a pool directory proposed on a filesystem that can back one.
type Suggestion struct {
	Path string `json:"path"`
	// State is SuggestionMissing, SuggestionReady or a quota.Reason* string.
	State string `json:"state"`
	// Command prepares the directory; empty when there is nothing to run.
	Command string `json:"command,omitempty"`
}

// PoolPath is the agent's verdict on one explicit pool directory.
type PoolPath struct {
	Path    string `json:"path"`
	Verdict string `json:"verdict"`
	Remedy  string `json:"remedy,omitempty"`
}
