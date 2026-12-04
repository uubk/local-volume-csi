// SPDX-License-Identifier: Apache-2.0

package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// The generated CRDs are what actually get installed. Assert the properties
// the design depends on are present in the YAML, not merely in the Go markers
// — a marker typo produces a silently permissive CRD.
func TestGeneratedCRDsCarryRequiredProperties(t *testing.T) {
	dir := filepath.Join("..", "..", "config", "crd", "bases")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	var yamls []os.DirEntry
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".yaml") {
			yamls = append(yamls, e)
		}
	}
	if len(yamls) != 3 {
		t.Fatalf("expected 3 generated CRDs, found %d", len(yamls))
	}

	for _, e := range yamls {
		body, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		raw := string(body)

		t.Run(e.Name(), func(t *testing.T) {
			if !strings.Contains(raw, "scope: Cluster") {
				t.Error("CRD is not cluster-scoped; all three kinds must be")
			}
			if !strings.Contains(raw, "localvolume.k8s.maxf.dev") {
				t.Error("wrong API group")
			}

			// selectableFields is a schema feature (Kubernetes 1.30+; our
			// floor is 1.27), not a word. Parse the CRD and check the actual
			// field rather than grepping the text — a doc comment that
			// merely mentions "selectableFields" (e.g.
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(body, &crd); err != nil {
				t.Fatalf("parse %s as a CustomResourceDefinition: %v", e.Name(), err)
			}
			for _, v := range crd.Spec.Versions {
				if len(v.SelectableFields) > 0 {
					t.Errorf("%s version %q declares selectableFields, which requires Kubernetes 1.30+; our floor is 1.27",
						e.Name(), v.Name)
				}
			}
		})
	}
}

func TestLocalVolumeCRDHasImmutabilityRules(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases",
		"localvolume.k8s.maxf.dev_localvolumes.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	yaml := string(body)

	for _, want := range []string{
		"nodeID is immutable",
		"poolName is immutable",
		"path is immutable",
	} {
		if !strings.Contains(yaml, want) {
			t.Errorf("generated CRD is missing the rule message %q", want)
		}
	}
	if !strings.Contains(yaml, "x-kubernetes-validations") {
		t.Error("no CEL validations reached the generated CRD")
	}
}
