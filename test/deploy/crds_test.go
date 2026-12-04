// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// The CRDs are chart TEMPLATES, gated by crds.install, rather than the
// crds/ directory Helm installs once and never touches again. Every
// other test in this package reads a pre-rendered file from
// test/deploy/testdata, and none of them can cover this: those renders
// take crds.install at its default of false, because what they assert is
// the set of workload objects, and a render with the flag off says
// nothing whatever about the flag on.
//
// So these three render the chart themselves, once per flag value. The
// flag is OPT-IN -- false is the default and the one the generated
// renders get for free -- so it is the true path that must be asked for
// explicitly here.

// chartDir is the chart, relative to this package.
var chartDir = filepath.Join("..", "..", "deploy", "charts", "local-volume-csi")

// ourGroup is the API group whose kinds cannot exist in a cluster until
// this chart's CRDs do.
const ourGroup = "localvolume.k8s.maxf.dev/"

// renderChart runs `helm template` over the chart and returns its
// objects indexed by "<Kind>/<name>", through the same decoder the
// generated renders go through.
//
// --kube-version is not optional and not a style choice: helm's
// Capabilities otherwise default to a hardcoded v1.20.0, which
// Chart.yaml's own kubeVersion (>=1.27.0-0) rejects, so every render
// here would fail on a constraint that has nothing to do with what is
// being tested. The value is read from the Makefile rather than written
// out again, so the two cannot drift.
func renderChart(t *testing.T, extra ...string) map[string]map[string]any {
	t.Helper()

	args := append([]string{
		"tool", "helm", "template", "local-volume-csi", chartDir,
		"--namespace", "kube-system",
		"--kube-version", envtestK8sVersion(t),
	}, extra...)

	cmd := exec.Command("go", args...)
	rendered, err := cmd.Output()
	if err != nil {
		var stderr string
		if exit, ok := err.(*exec.ExitError); ok {
			stderr = string(exit.Stderr)
		}
		t.Fatalf("rendering the chart with %v: %v\n%s", extra, err, stderr)
	}

	out := filepath.Join(t.TempDir(), "render.yaml")
	if err := os.WriteFile(out, rendered, 0o600); err != nil {
		t.Fatalf("writing the render: %v", err)
	}
	return loadObjects(t, out)
}

// envtestK8sVersion reads ENVTEST_K8S_VERSION out of the Makefile.
func envtestK8sVersion(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatalf("reading the Makefile: %v", err)
	}
	m := regexp.MustCompile(`(?m)^ENVTEST_K8S_VERSION\s*\?=\s*(\S+)`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("the Makefile no longer sets ENVTEST_K8S_VERSION; every render in this package needs a --kube-version the chart's kubeVersion accepts")
	}
	return string(m[1])
}

// crdNames returns the CRD names config/crd/bases holds, which is the
// only place a CRD in this repository is authored.
func crdNames(t *testing.T) []string {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join("..", "..", "config", "crd", "bases", "*.yaml"))
	if err != nil {
		t.Fatalf("globbing config/crd/bases: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no CRDs under config/crd/bases; this test cannot prove anything")
	}
	var names []string
	for _, p := range paths {
		names = append(names, "CustomResourceDefinition/"+crdDoc(t, p)["metadata"].(map[string]any)["name"].(string))
	}
	sort.Strings(names)
	return names
}

// crdDoc parses one generated CRD manifest.
func crdDoc(t *testing.T, path string) map[string]any {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var doc map[string]any
	if err := utilyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decoding %s: %v", path, err)
	}
	return doc
}

// TestChartRendersEveryCRDAndKeepsThemOnUninstall covers the two halves
// of the crds.install=true path, and the second is the one with teeth.
//
// A templated CRD is DELETED on `helm uninstall`, and deleting a CRD
// deletes every object of that kind: every LocalVolume descriptor in the
// cluster, which is what tells this driver which directory on which node
// belongs to which claim. The directories themselves survive, so the
// outcome is not an outage but a silent, permanent orphaning of every
// volume on every node -- recoverable only by hand. Helm's crds/
// directory could not be gated by a value, but it was never deleted
// either; helm.sh/resource-policy: keep is what buys that back, and it
// is why the CRDs may live in templates at all.
//
// The annotation comes from a +kubebuilder:metadata marker in
// api/v1alpha1, so it is asserted here over rendered output rather than
// over the marker: a marker that stopped reaching the manifest, a
// regenerated CRD that lost it, or a hand-edited chart template are all
// the same silent loss, and only the render sees all three.
//
// The expected SET comes from config/crd/bases rather than a literal
// list, so a fourth CRD type is covered from the moment it is generated
// -- and a chart template left behind for a CRD that no longer exists
// fails here too.
func TestChartRendersEveryCRDAndKeepsThemOnUninstall(t *testing.T) {
	objects := renderChart(t, "--set", "crds.install=true")

	var rendered []string
	for key := range objects {
		if strings.HasPrefix(key, "CustomResourceDefinition/") {
			rendered = append(rendered, key)
		}
	}
	sort.Strings(rendered)

	want := crdNames(t)
	if !reflect.DeepEqual(rendered, want) {
		t.Errorf("crds.install=true carries CRDs %v, config/crd/bases holds %v\nrun `make deploy-manifests`", rendered, want)
	}

	for _, key := range want {
		doc, ok := objects[key]
		if !ok {
			continue // reported by the set comparison above
		}
		policy, found, err := unstructured.NestedString(doc, "metadata", "annotations", "helm.sh/resource-policy")
		if err != nil || !found {
			t.Errorf("%s renders without helm.sh/resource-policy; `helm uninstall` would delete it and every object of that kind with it", key)
			continue
		}
		if policy != "keep" {
			t.Errorf("%s has helm.sh/resource-policy=%q, want \"keep\"", key, policy)
		}
	}
}

// TestCRDsInstallFalseLeavesTheRestOfTheReleaseIntact is the OFF half --
// which is also the DEFAULT half -- and it asserts the workloads
// precisely so that it cannot pass over a render that produced nothing
// at all.
//
// That is the shape this repository keeps getting wrong: a guard placed
// one level too high -- around the whole template directory, or an
// `{{- if }}` whose `{{- end }}` landed after the DaemonSet -- renders an
// empty release, which satisfies "no CRDs" completely. Since the flag
// defaults to false, that mistake would now be what EVERY default
// install got, so the driver still being there IS the requirement, not a
// sanity check.
//
// The flag is passed explicitly even though it matches the default, so
// that this test keeps testing the off path rather than whatever the
// default later becomes.
func TestCRDsInstallFalseLeavesTheRestOfTheReleaseIntact(t *testing.T) {
	objects := renderChart(t, "--set", "crds.install=false")

	for key := range objects {
		if strings.HasPrefix(key, "CustomResourceDefinition/") {
			t.Errorf("crds.install=false still renders %s", key)
		}
	}

	for _, key := range []string{
		"Deployment/local-volume-csi-controller",
		"DaemonSet/local-volume-csi-node",
		"CSIDriver/localvolume.k8s.maxf.dev",
	} {
		if _, ok := objects[key]; !ok {
			t.Errorf("crds.install=false also dropped %s; the flag hands the CRDs to somebody else, it does not turn the driver off", key)
		}
	}
}

// TestCRDsInstallTrueCreatesNoCustomResources pins the property the
// documented two-step install depends on.
//
// Helm resolves the REST mapping for EVERY manifest in a pass before it
// creates any of them (install.go's Build, ahead of the create), and a
// templated CRD is in that same pass. So a manifest that contains both a
// CRD and an object OF that CRD cannot be installed into a cluster that
// does not already have the CRD: it fails with "resource mapping not
// found" and creates nothing. That is why both READMEs document a first
// install with the pool disabled and the pool enabled on the upgrade.
//
// It is the crds.install=true render that has to stay free of our own
// kinds, and only that one. With the flag at its default there is no CRD
// in the pass at all, so the single-install recipe -- register the CRDs
// out of band, then install WITH a pool -- is legitimate. That recipe is
// not what `make e2e-deploy` runs: test/e2e/values.yaml sets
// crds.install=true, so the e2e takes the documented two-step install and
// exercises the OPT-IN path against a real cluster, which leaves the
// render tests in this file as the only cover the opt-out path has.
// If a custom resource is ever added to the opt-in path, the
// documented bootstrap stops working, and this is what says so -- while
// still requiring the CRDs themselves to be present, so it cannot be
// satisfied by a chart that renders nothing.
func TestCRDsInstallTrueCreatesNoCustomResources(t *testing.T) {
	objects := renderChart(t, "--set", "crds.install=true")

	var crds int
	for key, doc := range objects {
		if strings.HasPrefix(key, "CustomResourceDefinition/") {
			crds++
			continue
		}
		apiVersion, _, _ := unstructured.NestedString(doc, "apiVersion")
		if strings.HasPrefix(apiVersion, ourGroup) {
			t.Errorf("the crds.install=true render creates %s (%s), which cannot be installed in the same pass as the CRD that defines it; a first `helm install --set crds.install=true` into a fresh cluster now fails with \"resource mapping not found\"",
				key, apiVersion)
		}
	}
	if crds == 0 {
		t.Fatal("the crds.install=true render carries no CRDs at all, so this test proves nothing about the bootstrap it exists to protect")
	}
}
