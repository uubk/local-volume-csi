// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readTestdata returns the contents of a fixture under testdata/.
func readTestdata(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return string(raw)
}

// TestParseDocSplitsTheRealGeneratedDocument runs the actual pipeline
// (parseDoc, the plural check, assignSections and the page-writing loop
// in run) against a pinned snapshot of crd-ref-docs' real output for this
// repository's api/ packages, captured with:
//
//	go tool crd-ref-docs --source-path=./api --config=hack/crd-ref-docs.yaml \
//	  --renderer=markdown --output-path=testdata/real-generated.md
//
// The snapshot -- not a freshly regenerated document -- keeps this test
// from flaking whenever a field comment changes; the shape it exercises
// (three kinds, a supporting type reached through two spec/status parents,
// a supporting type reached through exactly one) is what matters here,
// not today's field list.
func TestParseDocSplitsTheRealGeneratedDocument(t *testing.T) {
	out := t.TempDir()
	if err := run([]string{
		"-in", filepath.Join("testdata", "real-generated.md"),
		"-out", out,
		"-crd-dir", filepath.Join("..", "..", "config", "crd", "bases"),
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	cases := []struct {
		kind, plural string
	}{
		{"LocalVolume", "localvolumes"},
		{"LocalVolumePool", "localvolumepools"},
		{"LocalVolumeNode", "localvolumenodes"},
	}
	for _, c := range cases {
		path := filepath.Join(out, strings.ToLower(c.kind)+".md")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("expected page for %s: %v", c.kind, err)
		}
		body := string(raw)
		for _, want := range []string{
			`"/` + c.kind + `"`,
			`"/` + c.plural + `"`,
			`"/v1alpha1/` + c.kind + `"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing alias %s", path, want)
			}
		}
		if !strings.Contains(body, "## "+c.kind) {
			t.Errorf("%s: missing \"## %s\" heading", path, c.kind)
		}
	}

	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatalf("read %s: %v", out, err)
	}
	wantEntries := len(cases) + 1 // + the generated _index.md landing page
	if len(entries) != wantEntries {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("got %d pages, want %d: %v", len(entries), wantEntries, names)
	}

	// M3: the landing page lists every kind actually split, not a
	// hand-maintained list that could drift from what crd-ref-docs found.
	index := string(readFileOrFatal(t, filepath.Join(out, "_index.md")))
	for _, c := range cases {
		if !strings.Contains(index, "/docs/api/"+strings.ToLower(c.kind)+"/") {
			t.Errorf("_index.md: missing a link to %s's page", c.kind)
		}
	}

	// AdoptionPolicy's only backlink is to LocalVolumePoolSpec, which in
	// turn backlinks to LocalVolumePool -- a two-hop walk that the old
	// positional split would have gotten wrong (AdoptionPolicy sorts
	// right after LocalVolume alphabetically, not LocalVolumePool).
	pool := string(readFileOrFatal(t, filepath.Join(out, "localvolumepool.md")))
	if !strings.Contains(pool, "### AdoptionPolicy") {
		t.Errorf("localvolumepool.md: expected AdoptionPolicy's section to be pulled onto this page")
	}
	lv := string(readFileOrFatal(t, filepath.Join(out, "localvolume.md")))
	if strings.Contains(lv, "AdoptionPolicy") {
		t.Errorf("localvolume.md: AdoptionPolicy belongs on localvolumepool.md, not here")
	}
}

// Rewrite only anchors whose targets resolve to a different page. Leave
// same-page and unknown anchors alone.
func TestRunRewritesCrossPageAnchors(t *testing.T) {
	out := t.TempDir()
	if err := run([]string{
		"-in", filepath.Join("testdata", "anchors.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "anchors-crd"),
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	foo := string(readFileOrFatal(t, filepath.Join(out, "foo.md")))

	if !strings.Contains(foo, "(#foospec)") {
		t.Errorf("foo.md: same-page anchor to FooSpec was rewritten, want it left as (#foospec):\n%s", foo)
	}
	if strings.Contains(foo, "(#barspec)") {
		t.Errorf("foo.md: cross-page anchor to BarSpec was left in-page, want it rewritten to a link to bar.md:\n%s", foo)
	}
	if !strings.Contains(foo, "(/docs/api/bar/#barspec)") {
		t.Errorf("foo.md: expected the cross-page anchor to BarSpec rewritten to (/docs/api/bar/#barspec):\n%s", foo)
	}
	if !strings.Contains(foo, "(#ghost)") {
		t.Errorf("foo.md: dangling anchor to Ghost (no section anywhere) should pass through unchanged as (#ghost):\n%s", foo)
	}
}

func readFileOrFatal(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// Duplicate names make section lookup ambiguous across API versions.
func TestParseDocErrorsOnDuplicateSectionName(t *testing.T) {
	_, err := parseDoc(readTestdata(t, "duplicate-section.md"))
	if err == nil {
		t.Fatal("parseDoc: expected an error for a duplicate \"#### Bar\" section, got nil")
	}
	if !strings.Contains(err.Error(), "Bar") {
		t.Errorf("parseDoc error %q does not name the duplicated section", err)
	}
}

// Reject a second API version rather than assigning its sections to the first.
func TestParseDocErrorsOnMultipleVersionHeadings(t *testing.T) {
	_, err := parseDoc(readTestdata(t, "duplicate-version.md"))
	if err == nil {
		t.Fatal("parseDoc: expected an error for two \"## group/version\" headings, got nil")
	}
}

// TestAssignSectionsResolvesThroughADeadParent covers a type whose
// "_Appears in:_" list names one parent that resolves to a kind and one
// that names no section at all (as a pruned Spec/Status/List type would):
// the type still lands on the resolving parent's page, and M4's warning
// names the dead parent instead of resolving silently.
func TestAssignSectionsResolvesThroughADeadParent(t *testing.T) {
	d, err := parseDoc(readTestdata(t, "multi-parent.md"))
	if err != nil {
		t.Fatalf("parseDoc: %v", err)
	}
	var warnings bytes.Buffer
	assigned, err := d.assignSections(&warnings)
	if err != nil {
		t.Fatalf("assignSections: %v", err)
	}
	found := false
	for _, name := range assigned["Foo"] {
		if name == "Shared" {
			found = true
		}
	}
	if !found {
		t.Errorf("assignSections()[%q] = %v, want it to contain %q", "Foo", assigned["Foo"], "Shared")
	}

	if !strings.Contains(warnings.String(), "Shared") || !strings.Contains(warnings.String(), "GhostSpec") {
		t.Errorf("assignSections: expected a warning naming Shared's unresolved parent GhostSpec, got %q", warnings.String())
	}
}

// TestAssignSectionsErrorsOnAnUnresolvableParent covers a type whose
// backlink walk never bottoms out at a Resource Type at all: it must fail
// the build rather than being silently dropped from every page, per the
// package doc comment's promise.
func TestAssignSectionsErrorsOnAnUnresolvableParent(t *testing.T) {
	d, err := parseDoc(readTestdata(t, "unresolvable.md"))
	if err != nil {
		t.Fatalf("parseDoc: %v", err)
	}
	_, err = d.assignSections(io.Discard)
	if err == nil {
		t.Fatal("assignSections: expected an error for Orphan's unresolvable backlink, got nil")
	}
	if !strings.Contains(err.Error(), "Orphan") {
		t.Errorf("assignSections error %q does not name the unresolved section", err)
	}
}

// LocalVolumeClass distinguishes the declared plural, localvolumeclasses,
// from lowercasing the kind and appending an s.
func TestRunProducesACorrectAliasForAnIrregularPlural(t *testing.T) {
	out := filepath.Join(t.TempDir(), "pages")
	if err := run([]string{
		"-in", filepath.Join("testdata", "irregular-plural.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "irregular-plural-crd"),
	}); err != nil {
		t.Fatalf("run: expected LocalVolumeClass's irregular plural to succeed, got: %v", err)
	}

	path := filepath.Join(out, "localvolumeclass.md")
	body := string(readFileOrFatal(t, path))
	if !strings.Contains(body, `"/localvolumeclasses"`) {
		t.Errorf("%s: missing the real-plural alias \"/localvolumeclasses\":\n%s", path, body)
	}
	if strings.Contains(body, `"/localvolumeclasss"`) {
		t.Errorf("%s: has the naive-guess alias \"/localvolumeclasss\", which would 404:\n%s", path, body)
	}
}

func TestRunErrorsWhenNoCRDDeclaresAKind(t *testing.T) {
	out := filepath.Join(t.TempDir(), "pages")
	err := run([]string{
		"-in", filepath.Join("testdata", "irregular-plural.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "anchors-crd"), // declares Foo and Bar, not LocalVolumeClass
	})
	if err == nil {
		t.Fatal("run: expected an error for a kind no CRD manifest declares, got nil")
	}
	if !strings.Contains(err.Error(), "LocalVolumeClass") {
		t.Errorf("run error %q does not name the undeclared kind", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Errorf("run: expected no output directory to be created, got %v", statErr)
	}
}

// A renamed or removed kind must no longer publish its generated page or aliases.
func TestRunPrunesAStalePage(t *testing.T) {
	out := t.TempDir()
	stalePath := filepath.Join(out, "oldkind.md")
	if err := os.WriteFile(stalePath, []byte("---\ntitle: OldKind\n---\n"+generatedMarker+"\nstale\n"), 0o644); err != nil {
		t.Fatalf("seed stale page: %v", err)
	}

	if err := run([]string{
		"-in", filepath.Join("testdata", "anchors.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "anchors-crd"),
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Errorf("oldkind.md: expected the stale page to be pruned, stat error = %v", err)
	}
	for _, want := range []string{"foo.md", "bar.md", "_index.md"} {
		if _, err := os.Stat(filepath.Join(out, want)); err != nil {
			t.Errorf("%s: expected this run's own page to survive pruning: %v", want, err)
		}
	}
}

// Failure to resolve a section precedes all writes and pruning.
func TestRunLeavesOutputUntouchedOnFailure(t *testing.T) {
	out := t.TempDir()
	stalePath := filepath.Join(out, "oldkind.md")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o644); err != nil {
		t.Fatalf("seed stale page: %v", err)
	}

	err := run([]string{
		"-in", filepath.Join("testdata", "unresolvable.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "anchors-crd"),
	})
	if err == nil {
		t.Fatal("run: expected an error for Orphan's unresolvable backlink, got nil")
	}

	raw, statErr := os.ReadFile(stalePath)
	if statErr != nil {
		t.Fatalf("oldkind.md: expected the failed run to leave it in place, stat error = %v", statErr)
	}
	if string(raw) != "stale" {
		t.Errorf("oldkind.md: expected its content untouched, got %q", raw)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatalf("read %s: %v", out, err)
	}
	if len(entries) != 1 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected only the pre-existing oldkind.md in %s after a failed run, got %v", out, names)
	}
}

// An empty plural would alias the page to the site root; report the offending kind.
func TestLoadPluralsErrorsOnEmptyPlural(t *testing.T) {
	_, err := loadPlurals(filepath.Join("testdata", "empty-plural-crd"))
	if err == nil {
		t.Fatal("loadPlurals: expected an error for an empty spec.names.plural, got nil")
	}
	if !strings.Contains(err.Error(), "emptyplural.yaml") {
		t.Errorf("loadPlurals error %q does not name the offending manifest", err)
	}
	if !strings.Contains(err.Error(), "EmptyPlural") {
		t.Errorf("loadPlurals error %q does not name the offending kind", err)
	}
}

// On a case-insensitive filesystem, writing foo.md may preserve the existing
// spelling Foo.md. Pruning must not remove the page just written. On a
// case-sensitive filesystem these are distinct files, so there is no collision.
func TestRunSurvivesACaseCollisionWithAPreexistingPage(t *testing.T) {
	out := t.TempDir()
	stalePath := filepath.Join(out, "Foo.md")
	if err := os.WriteFile(stalePath, []byte("pre-existing, differently cased"), 0o644); err != nil {
		t.Fatalf("seed differently-cased page: %v", err)
	}

	if err := run([]string{
		"-in", filepath.Join("testdata", "anchors.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "anchors-crd"),
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	path := filepath.Join(out, "foo.md")
	body := string(readFileOrFatal(t, path))
	if !strings.Contains(body, "## Foo") {
		t.Errorf("%s: expected this run's freshly generated Foo page to survive the case collision with the pre-existing Foo.md, got %q", path, body)
	}
}

// With an unrelated output directory, even top-level Markdown is safe to keep
// unless it carries the generated marker. Nested pages and non-Markdown files
// are outside the prune glob.
func TestRunDoesNotPruneUnrelatedMarkdownInAWrongOutDir(t *testing.T) {
	out := t.TempDir()
	seed := map[string]string{
		"README.md":   "# unrelated project\n",
		"overview.md": "hand-written overview, nothing to do with CRDs\n",
		"sub/keep.md": "nested, never matched by the top-level glob\n",
		"logo.svg":    "<svg></svg>\n",
	}
	for name, content := range seed {
		path := filepath.Join(out, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	if err := run([]string{
		"-in", filepath.Join("testdata", "anchors.md"),
		"-out", out,
		"-crd-dir", filepath.Join("testdata", "anchors-crd"),
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	for name, want := range seed {
		got := string(readFileOrFatal(t, filepath.Join(out, name)))
		if got != want {
			t.Errorf("%s: expected the unrelated file to survive untouched, got %q, want %q", name, got, want)
		}
	}
	for _, want := range []string{"foo.md", "bar.md", "_index.md"} {
		if _, err := os.Stat(filepath.Join(out, want)); err != nil {
			t.Errorf("%s: expected this run's own page to still be written: %v", want, err)
		}
	}
}
