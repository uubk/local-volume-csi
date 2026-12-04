// SPDX-License-Identifier: Apache-2.0

package nodeexec

import (
	"runtime"
	"strings"
	"testing"
)

// TestLimaIsTheDefaultAndReproducesTodaysInvocation pins the argv this
// package inherited, element for element.
//
// The whole seam is a refactor of two working call sites, so the one
// thing that must not change is what the default mode executes. Compared
// as a slice rather than as a joined string: `limactl shell vm -- sudo sh
// -c "a b"` and `limactl shell vm -- sudo sh -c a b` join identically and
// mean different things.
func TestLimaIsTheDefaultAndReproducesTodaysInvocation(t *testing.T) {
	want := []string{"limactl", "shell", "vm-name", "--", "sudo", "sh", "-c", "echo hi"}
	// "" is the default rather than a synonym: an unset E2E_NODE_EXEC
	// reaches Command as the empty string, and a developer who has never
	// heard of this variable must get exactly today's behaviour.
	for _, mode := range []string{"", ModeLima} {
		got, err := Command(mode, "vm-name", "darwin", "echo hi")
		if err != nil {
			t.Fatalf("Command(%q, ...): %v", mode, err)
		}
		if len(got) != len(want) {
			t.Fatalf("Command(%q, ...) = %q, want %q", mode, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("Command(%q, ...)[%d] = %q, want %q", mode, i, got[i], want[i])
			}
		}
	}
}

// TestLimaWithoutAVMRefuses keeps framework_test.go's fail-loud contract.
//
// E2E_VM names which VM the node commands reach. Defaulting it would not
// fail cleanly on a developer whose VM is named something else -- it would
// run xfs_quota against the wrong machine and report its answer as this
// one's.
func TestLimaWithoutAVMRefuses(t *testing.T) {
	got, err := Command(ModeLima, "", "linux", "echo hi")
	if err == nil {
		t.Fatalf("Command(lima, no VM) returned %q and no error", got)
	}
	if got != nil {
		t.Errorf("Command(lima, no VM) returned argv %q alongside its error; a caller that checks only the error would run it", got)
	}
	if !strings.Contains(err.Error(), "E2E_VM") {
		t.Errorf("the error is %q; it must name E2E_VM, which is what the reader has to set", err)
	}
}

// TestLocalRunsOnTheMachineItself is the CI shape: the runner IS the node.
//
// vm is passed and must be ignored, not rejected. The Makefile's test-e2e
// target exports E2E_VM unconditionally, so a local-mode run in CI
// arrives here with both set, and refusing that combination would fail
// every CI run for a variable that means nothing in this mode.
func TestLocalRunsOnTheMachineItself(t *testing.T) {
	want := []string{"sudo", "sh", "-c", "echo hi"}
	for _, vm := range []string{"", "ignored-vm-name"} {
		got, err := Command(ModeLocal, vm, "linux", "echo hi")
		if err != nil {
			t.Fatalf("Command(local, vm=%q): %v", vm, err)
		}
		if len(got) != len(want) {
			t.Fatalf("Command(local, vm=%q) = %q, want %q", vm, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("Command(local, vm=%q)[%d] = %q, want %q", vm, i, got[i], want[i])
			}
		}
	}
}

// TestLocalRefusesANonLinuxHost is the guard this package exists for.
//
// `local` means "run as root, here". test/e2e/legacygc_test.go's
// removeTreeOnNode deletes directories under the pool path, so one stray
// E2E_NODE_EXEC=local in a developer's shell would point `sudo rm -rf` at
// the developer's own machine instead of a disposable VM. Every other
// misconfiguration in this package fails a test run; this one damages the
// host, so it is refused by construction rather than documented.
func TestLocalRefusesANonLinuxHost(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		got, err := Command(ModeLocal, "", goos, "rm -rf /var/lib/local-volume/x")
		if err == nil {
			t.Fatalf("Command(local, goos=%s) returned %q and no error", goos, got)
		}
		if got != nil {
			t.Errorf("Command(local, goos=%s) returned argv %q alongside its error", goos, got)
		}
		if !strings.Contains(err.Error(), goos) {
			t.Errorf("the error is %q; it must name the GOOS it refused, which is the fact the reader does not already know", err)
		}
	}
}

// TestAnUnknownModeDoesNotFallBackToLima is the quiet one.
//
// A typo -- E2E_NODE_EXEC=locl -- must stop the run, not silently select
// the default. In CI that fallback is a `limactl` that does not exist and
// a confusing failure far from its cause; the point of asserting the nil
// argv as well as the error is that returning today's lima argv "just in
// case" would satisfy an error-only assertion.
func TestAnUnknownModeDoesNotFallBackToLima(t *testing.T) {
	got, err := Command("locl", "vm-name", "linux", "echo hi")
	if err == nil {
		t.Fatalf("Command(locl, ...) returned %q and no error", got)
	}
	if got != nil {
		t.Errorf("Command(locl, ...) fell back to %q instead of refusing", got)
	}
	for _, want := range []string{ModeLima, ModeLocal} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error is %q; it must name %q, since the reader's next move is to pick one", err, want)
		}
	}
}

// Preserve the whole script, including quotes, shell operators and newlines,
// as one argument.
func TestTheScriptIsPassedAsOneArgument(t *testing.T) {
	script := "mkdir -p '/var/lib/local-volume/a b' && echo 'done'\necho second"
	for _, tc := range []struct{ mode, vm string }{
		{ModeLima, "vm-name"},
		{ModeLocal, ""},
	} {
		got, err := Command(tc.mode, tc.vm, "linux", script)
		if err != nil {
			t.Fatalf("Command(%q, ...): %v", tc.mode, err)
		}
		if last := got[len(got)-1]; last != script {
			t.Errorf("Command(%q, ...) last argv element = %q, want the script verbatim %q", tc.mode, last, script)
		}
		for _, arg := range got[:len(got)-1] {
			if strings.Contains(arg, "echo") {
				t.Errorf("Command(%q, ...) leaked script text into argv element %q", tc.mode, arg)
			}
		}
	}
}

// TestCommandHereUsesThisMachinesGOOS covers the convenience wrapper that
// supplies goos on the caller's behalf.
//
// test/e2e cannot pass runtime.GOOS itself under the name "runtime":
// framework_test.go already imports k8s.io/apimachinery/pkg/runtime under
// that name. CommandHere is what lets a caller in that position still get
// the non-linux refusal without importing stdlib "runtime" under some
// other name just to do it.
//
// This package deliberately carries no build tag, so this very test runs
// under `make test` both on a developer's darwin laptop and on
// ci.yml's ubuntu-24.04 runner -- and an assertion written for only one
// of those hosts is a CI break waiting for the other. It branches on
// runtime.GOOS so each host is held to the behaviour that actually
// applies to it: CommandHere(ModeLocal, ...) must succeed on linux
// (what CI's runner is) and must be refused everywhere else (what a
// developer's laptop is).
func TestCommandHereUsesThisMachinesGOOS(t *testing.T) {
	got, err := CommandHere(ModeLocal, "", "echo hi")
	if runtime.GOOS == "linux" {
		want := []string{"sudo", "sh", "-c", "echo hi"}
		if err != nil {
			t.Fatalf("CommandHere(local, ...) on linux: %v", err)
		}
		if len(got) != len(want) {
			t.Fatalf("CommandHere(local, ...) = %q, want %q", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("CommandHere(local, ...)[%d] = %q, want %q", i, got[i], want[i])
			}
		}
	} else {
		if err == nil {
			t.Fatalf("CommandHere(local, ...) returned %q and no error on %s", got, runtime.GOOS)
		}
		if got != nil {
			t.Errorf("CommandHere(local, ...) returned argv %q alongside its error", got)
		}
		if !strings.Contains(err.Error(), runtime.GOOS) {
			t.Errorf("the error is %q; it must name %s, the GOOS CommandHere supplied", err, runtime.GOOS)
		}
	}

	want := []string{"limactl", "shell", "vm-name", "--", "sudo", "sh", "-c", "echo hi"}
	got, err = CommandHere("", "vm-name", "echo hi")
	if err != nil {
		t.Fatalf("CommandHere(\"\", vm-name, ...): %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("CommandHere(\"\", vm-name, ...) = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("CommandHere(\"\", vm-name, ...)[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
