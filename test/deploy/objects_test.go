// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// basePath is the GENERATED kustomize base. Tests read this rather than
// the chart deliberately: a template that renders nothing at all would
// satisfy any assertion made against the template text, and would fail
// every assertion made against its output.
var basePath = filepath.Join("..", "..", "deploy", "kustomize", "base", "resources.yaml")

// loadObjects parses a generated multi-document YAML file and indexes it
// by "<Kind>/<name>". Every loader in this package -- one per generated
// render -- calls this rather than decoding its own file, so the decode
// mechanism and its guards cannot drift between them the way loadBase and
// loadAllEnabled once did.
func loadObjects(t *testing.T, path string) map[string]map[string]any {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening %s: %v\nrun `make deploy-manifests`", path, err)
	}
	// Opened read-only; a failed Close here cannot lose anything.
	defer func() { _ = f.Close() }()

	out := map[string]map[string]any{}
	// utilyaml.NewYAMLToJSONDecoder's Decode method is deliberately NOT
	// used here: it unmarshals each document through sigs.k8s.io/yaml's
	// plain Unmarshal, which decodes every whole number as float64.
	// unstructured.NestedInt64 (needed by controller_test.go's replica
	// and minAvailable assertions, and by storage_test.go's
	// projectIDRange assertion) requires an exact int64, so that path
	// makes any integer field unreadable regardless of what the chart
	// renders.
	reader := utilyaml.NewYAMLReader(bufio.NewReader(f))
	for {
		chunk, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("splitting %s into documents: %v", path, err)
		}
		var doc map[string]any
		if err := utilyaml.Unmarshal(chunk, &doc); err != nil {
			t.Fatalf("decoding %s: %v", path, err)
		}
		if len(doc) == 0 {
			continue // helm emits empty documents for disabled templates
		}
		kind, _, _ := unstructured.NestedString(doc, "kind")
		name, _, _ := unstructured.NestedString(doc, "metadata", "name")
		if kind == "" || name == "" {
			t.Fatalf("document with kind=%q name=%q in %s", kind, name, path)
		}
		out[kind+"/"+name] = doc
	}
	if len(out) == 0 {
		t.Fatalf("%s contained no objects", path)
	}
	return out
}

// loadBase parses the generated kustomize base.
func loadBase(t *testing.T) map[string]map[string]any {
	t.Helper()
	return loadObjects(t, basePath)
}

// object returns one indexed document, failing the test if it is absent.
func object(t *testing.T, objects map[string]map[string]any, key string) map[string]any {
	t.Helper()
	doc, ok := objects[key]
	if !ok {
		t.Fatalf("no %s in the generated base; it has %d objects", key, len(objects))
	}
	return doc
}
