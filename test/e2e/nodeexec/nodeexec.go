// SPDX-License-Identifier: Apache-2.0

// Package nodeexec decides how the e2e suite runs a root shell command on
// the machine hosting the pool.
//
// The suite has two worlds. On a developer's laptop the node is a Lima VM
// and the suite runs on the host outside it, so every node-level command
// goes through `limactl shell`. On a GitHub runner the runner IS the node
// and the suite runs on it, so the same command is a plain `sudo`. One
// selector, chosen by E2E_NODE_EXEC, is what lets both run the same tests
// through the same make targets.
//
// This is a package of its own, with no //go:build e2e tag, deliberately.
// test/e2e is behind that tag -- `make test` cannot reach it and its
// TestMain refuses to start without a cluster -- and the tag is an
// invariant the Makefile's lint recipe states. Putting an untagged file
// inside test/e2e to make this testable would break it. The
// selection needs a real test more than most of the suite does, because
// its worst failure is silent and lands on the developer's own
// filesystem rather than on a disposable VM.
package nodeexec

import (
	"fmt"
	"runtime"
)

const (
	// ModeLima runs the script inside a Lima VM named by E2E_VM. The
	// default, and byte-for-byte what this suite did before the seam
	// existed.
	ModeLima = "lima"
	// ModeLocal runs the script on the machine running the test, as root.
	// What CI uses, where the runner is the node.
	ModeLocal = "local"
)

// Command returns the argv that runs script as root on the node.
//
// mode is E2E_NODE_EXEC, empty for unset. vm is E2E_VM. goos is the
// caller's runtime.GOOS, passed in rather than read here so that the
// non-Linux refusal below can be tested on the machine it protects.
// script is a shell script, passed to `sh -c` as a single argument.
func Command(mode, vm, goos, script string) ([]string, error) {
	switch mode {
	case "", ModeLima:
		if vm == "" {
			return nil, fmt.Errorf("E2E_NODE_EXEC=%s needs E2E_VM to name the Lima VM to run in; run `make test-e2e`, which sets it", ModeLima)
		}
		return []string{"limactl", "shell", vm, "--", "sudo", "sh", "-c", script}, nil
	case ModeLocal:
		// Refused rather than documented. `local` means "as root, here",
		// and the suite's node commands delete directories under the pool
		// path -- so on a developer's machine this mode would point
		// `sudo rm -rf` at their own filesystem instead of a VM. The e2e
		// VM is Linux and so is every runner, so nothing legitimate is
		// lost by making the mistake impossible.
		if goos != "linux" {
			return nil, fmt.Errorf("E2E_NODE_EXEC=%s runs node commands as root on THIS machine, and this machine is %s, not linux; it is meant for a CI runner that is itself the node. Use %s (the default) against a Lima VM", ModeLocal, goos, ModeLima)
		}
		// vm is ignored, not rejected: the Makefile exports E2E_VM
		// unconditionally, so a CI run legitimately arrives with both set.
		return []string{"sudo", "sh", "-c", script}, nil
	default:
		return nil, fmt.Errorf("E2E_NODE_EXEC=%q is not a mode; it is %q (the default, via a Lima VM) or %q (as root on this machine)", mode, ModeLima, ModeLocal)
	}
}

// CommandHere is Command for the machine it is called on.
//
// test/e2e cannot import stdlib "runtime" to supply goos itself:
// framework_test.go already imports k8s.io/apimachinery/pkg/runtime under
// that name and calls runtime.NewScheme(), so the identifier is taken.
// Keeping the goos parameter on Command is what makes the refusal above
// testable from a machine that is not the one being refused.
func CommandHere(mode, vm, script string) ([]string, error) {
	return Command(mode, vm, runtime.GOOS, script)
}
