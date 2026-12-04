// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// commands are the two binaries this project ships as images.
var commands = []string{"controller", "node-agent"}

// koConfig is the subset of .ko.yaml this test reads.
type koConfig struct {
	DefaultBaseImage   string            `json:"defaultBaseImage"`
	BaseImageOverrides map[string]string `json:"baseImageOverrides"`
}

// TestKoConfigPinsABaseForEachCommand fails if a command has no
// explicitly pinned base.
func TestKoConfigPinsABaseForEachCommand(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".ko.yaml"))
	if err != nil {
		t.Fatalf("reading .ko.yaml: %v", err)
	}
	var cfg koConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parsing .ko.yaml: %v", err)
	}

	bases := map[string]string{}
	for _, cmd := range commands {
		importPath := "github.com/uubk/local-volume-csi/cmd/" + cmd
		base, ok := cfg.BaseImageOverrides[importPath]
		if !ok {
			t.Errorf("no baseImageOverrides entry for %s", importPath)
			continue
		}
		if base == "" || base == "scratch" {
			t.Errorf("%s base is %q; scratch lacks /etc/nsswitch.conf and CA certificates", importPath, base)
			continue
		}
		bases[cmd] = base
	}

	// The doc comment above claims the two commands need DIFFERENT
	// bases; assert that, not just that each is present. Without this,
	// pinning both commands to the same base would pass every check
	// above while violating the stated invariant.
	if controller, node := bases["controller"], bases["node-agent"]; controller != "" && node != "" && controller == node {
		t.Errorf("controller and node-agent both pin base %q; the node agent mounts and chowns and cannot run as the nonroot user the controller should", controller)
	}
}

// TestBothCommandsBuildStaticallyWithoutCgo pins the measurement the
// whole image strategy rests on.
func TestBothCommandsBuildStaticallyWithoutCgo(t *testing.T) {
	for _, cmd := range commands {
		t.Run(cmd, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), cmd)
			build := exec.Command("go", "build", "-o", out, "./cmd/"+cmd)
			build.Dir = filepath.Join("..", "..")
			build.Env = append(os.Environ(),
				"CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64")
			if combined, err := build.CombinedOutput(); err != nil {
				t.Fatalf("building cmd/%s with CGO_ENABLED=0: %v\n%s", cmd, err, combined)
			}

			f, err := elf.Open(out)
			if err != nil {
				t.Fatalf("opening the built binary as ELF: %v", err)
			}
			// Opened read-only; a failed Close here cannot lose anything.
			defer func() { _ = f.Close() }()

			for _, prog := range f.Progs {
				if prog.Type == elf.PT_INTERP {
					t.Errorf("cmd/%s has a PT_INTERP header, so it is dynamically linked", cmd)
				}
			}
			// DynString returns an error for a binary with no dynamic
			// section at all, which is exactly the case we want.
			if needed, err := f.DynString(elf.DT_NEEDED); err == nil && len(needed) > 0 {
				t.Errorf("cmd/%s links against %v", cmd, needed)
			}
		})
	}
}

// TestLintVetsTheE2EBuildTag asserts its own guard exists.
func TestLintVetsTheE2EBuildTag(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatalf("reading the Makefile: %v", err)
	}

	recipe, ok := makeRecipe(string(raw), "lint")
	if !ok {
		t.Fatalf("the Makefile has no `lint` target; `make lint` is this repo's vet entry point")
	}

	var found bool
	for _, line := range recipe {
		// A recipe comment mentioning the flags is not the pass.
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		// The recipe says `$(GO) vet`, and GO ?= go at the top of the
		// file. Substituting the one variable here keeps the match on
		// the literal "go vet" a reader would search for, without
		// pulling in a Make expander.
		if line := strings.ReplaceAll(line, "$(GO)", "go"); strings.Contains(line, "go vet") &&
			strings.Contains(line, "-tags e2e") {
			found = true
		}
	}
	if !found {
		t.Errorf("the `lint` recipe is %q and contains no `go vet ... -tags e2e` pass; "+
			"without it //go:build e2e hides test/e2e from the linter as well as from "+
			"`make test`, and the e2e suite rots uncompiled with every suite still green "+
			"", recipe)
	}
}

// makeRecipe returns the recipe lines of one Make target.
func makeRecipe(makefile, target string) ([]string, bool) {
	lines := strings.Split(makefile, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, target+":") {
			continue
		}
		var recipe []string
		for _, next := range lines[i+1:] {
			if strings.TrimSpace(next) == "" {
				continue
			}
			if !strings.HasPrefix(next, "\t") {
				break
			}
			recipe = append(recipe, strings.TrimPrefix(next, "\t"))
		}
		return recipe, true
	}
	return nil, false
}
