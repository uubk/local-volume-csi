// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// TestChartDefaultsToPublishedImages pins the two halves of an install
// that works with no --set at all.
//
// The tag is deliberately empty in values.yaml and falls back to
// .Chart.AppVersion in the templates, so `helm package --app-version X`
// sets the chart version and the image tag together. Hardcoding a tag
// here instead would mean every release needed two edits, and the release
// where someone made only one would install a chart pointing at an image
// that does not exist.
func TestChartDefaultsToPublishedImages(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "charts", "local-volume-csi", "values.yaml"))
	if err != nil {
		t.Fatalf("read values.yaml: %v", err)
	}
	values := string(b)
	for _, want := range []string{
		"ghcr.io/uubk/local-volume-csi/controller",
		"ghcr.io/uubk/local-volume-csi/node-agent",
	} {
		if !strings.Contains(values, want) {
			t.Errorf("values.yaml does not default an image to %q", want)
		}
	}
	if strings.Contains(values, "local-volume/controller") || strings.Contains(values, "local-volume/node-agent") {
		t.Error("values.yaml still defaults to the local `make images` reference, which exists only in a developer's containerd")
	}
}

// chartYAML is the subset of Chart.yaml this test reads.
type chartYAML struct {
	AppVersion string `json:"appVersion"`
}

// chartAppVersion reads the chart's own appVersion, rather than
// hardcoding "0.1.0" here: the template's fallback is to
// .Chart.AppVersion, and pinning a second copy of that string in this
// test would let the two drift apart silently.
func chartAppVersion(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "charts", "local-volume-csi", "Chart.yaml"))
	if err != nil {
		t.Fatalf("read Chart.yaml: %v", err)
	}
	var chart chartYAML
	if err := yaml.Unmarshal(b, &chart); err != nil {
		t.Fatalf("parse Chart.yaml: %v", err)
	}
	if chart.AppVersion == "" {
		t.Fatalf("Chart.yaml has no appVersion")
	}
	return chart.AppVersion
}

// containerImage returns one container's image from a pod template.
func containerImage(t *testing.T, doc map[string]any, name string, path ...string) string {
	t.Helper()
	containers, found, err := unstructured.NestedSlice(doc, path...)
	if err != nil || !found {
		t.Fatalf("%v: found=%v err=%v", path, found, err)
	}
	for _, entry := range containers {
		container, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("container entry is %T, not a map", entry)
		}
		got, _, _ := unstructured.NestedString(container, "name")
		if got != name {
			continue
		}
		image, _, _ := unstructured.NestedString(container, "image")
		return image
	}
	t.Fatalf("no container named %q under %v", name, path)
	return ""
}

// TestDefaultRenderPullsPublishedImagesTaggedByAppVersion asserts that
// the fallback in the templates actually fires: with no --set at all,
// both first-party images resolve to the published repository at the
// chart's own appVersion.
func TestDefaultRenderPullsPublishedImagesTaggedByAppVersion(t *testing.T) {
	appVersion := chartAppVersion(t)
	objects := loadBase(t)

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	controllerImage := containerImage(t, deployment, "controller", "spec", "template", "spec", "containers")
	wantController := "ghcr.io/uubk/local-volume-csi/controller:" + appVersion
	if controllerImage != wantController {
		t.Errorf("controller image = %q, want %q", controllerImage, wantController)
	}

	daemonset := object(t, objects, "DaemonSet/local-volume-csi-node")
	nodeImage := containerImage(t, daemonset, "node-agent", "spec", "template", "spec", "containers")
	wantNode := "ghcr.io/uubk/local-volume-csi/node-agent:" + appVersion
	if nodeImage != wantNode {
		t.Errorf("node-agent image = %q, want %q", nodeImage, wantNode)
	}
}
