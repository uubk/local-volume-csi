// SPDX-License-Identifier: Apache-2.0

// Command splitapidocs turns crd-ref-docs' single generated page into one
// Hugo content page per CRD kind, each carrying the aliases that let a
// reader resolve a manifest's `kind:`, its `kubectl get` plural and its
// versioned form as a URL under this repository's CRD group -- which is
// also the docs site's hostname.
//
// crd-ref-docs documents every type it discovers on one flat,
// alphabetically sorted page, with an "_Appears in:_" backlink under each
// supporting type naming its parent(s). That ordering interleaves one
// kind's own supporting types with another's -- LocalVolumePoolSpec sorts
// right after the LocalVolumePool heading, but LocalVolumeSpec (which
// belongs to LocalVolume, not LocalVolumePool) sorts after
// LocalVolumePoolSpec too -- so splitting positionally at each kind
// heading would misattribute most of the document to whichever kind
// happens to be nearest. This program instead walks the "_Appears in:_"
// backlinks up to whichever Resource Type they transitively belong to,
// and assigns each supporting type's section to that kind's page
// (duplicating a type onto more than one page if more than one kind's
// tree reaches it, as LocalVolumeSpec's QuotaMode field does with
// LocalVolumePoolSpec's).
//
// A backlink that never bottoms out at a Resource Type -- because
// crd-ref-docs stopped emitting an "_Appears in:_" list the walk expects,
// say -- fails the build rather than silently dropping the section:
// crd-ref-docs' output shape changing out from under this program should
// be loud, the same way a kind with no matching CRD manifest is loud
// below.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "splitapidocs:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("splitapidocs", flag.ContinueOnError)
	in := fs.String("in", "", "path to crd-ref-docs' generated markdown")
	out := fs.String("out", "", "directory to write one page per kind into")
	crdDir := fs.String("crd-dir", "config/crd/bases", "directory of CRD YAML manifests, for plural validation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *out == "" {
		return fmt.Errorf("-in and -out are required")
	}

	raw, err := os.ReadFile(*in)
	if err != nil {
		return fmt.Errorf("read %s: %w", *in, err)
	}

	d, err := parseDoc(string(raw))
	if err != nil {
		return err
	}

	plurals, err := loadPlurals(*crdDir)
	if err != nil {
		return err
	}

	for _, kind := range d.kinds {
		if _, ok := plurals[kind]; !ok {
			return fmt.Errorf("no CRD under %s declares spec.names.kind: %s -- run `make manifests` or pass -crd-dir", *crdDir, kind)
		}
	}

	assigned, err := d.assignSections(os.Stderr)
	if err != nil {
		return err
	}

	byAnchor := map[string]string{}
	for name := range d.index {
		byAnchor[strings.ToLower(name)] = name
	}
	pages := pageAnchors(d, assigned)

	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}

	indexName := "_index.md"
	intended := make([]string, 0, len(d.kinds)+1)
	for _, kind := range d.kinds {
		intended = append(intended, strings.ToLower(kind)+".md")
	}
	intended = append(intended, indexName)
	if err := resolveCaseCollisions(*out, intended); err != nil {
		return err
	}

	written := map[string]bool{}
	for _, kind := range d.kinds {
		var body strings.Builder
		body.WriteString(rewriteHeading(d.sections[d.index[kind]].lines, "## "))
		for _, name := range assigned[kind] {
			body.WriteString("\n")
			body.WriteString(rewriteHeading(d.sections[d.index[name]].lines, "### "))
		}

		rewritten := rewriteAnchors(body.String(), kind, byAnchor, pages)
		page := frontMatter(kind, plurals[kind], d.version) + "\n" + strings.TrimRight(rewritten, "\n") + "\n"
		name := strings.ToLower(kind) + ".md"
		path := filepath.Join(*out, name)
		if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		written[name] = true
	}

	indexPath := filepath.Join(*out, indexName)
	if err := os.WriteFile(indexPath, []byte(indexPage(d.kinds, plurals, d.version)), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", indexPath, err)
	}
	written[indexName] = true

	return prune(*out, written, os.Stderr)
}

// resolveCaseCollisions removes, from dir, any existing file whose name
// matches one of names case-insensitively but not byte-for-byte. It runs
// before the write loop below touches anything.
//
// On a case-insensitive filesystem -- APFS, i.e. macOS, this project's
// development platform -- os.WriteFile("localvolume.md", ...) when
// "LocalVolume.md" already exists on disk does not create a second file:
// it writes through to that existing inode and *keeps the existing name*.
// A later filepath.Glob then returns "LocalVolume.md", the written-set
// lookup keyed by the exact intended "localvolume.md" misses, and prune
// deleted the page this run had just written -- silently, with exit 0.
//
// Comparing names case-insensitively inside prune instead would have
// stopped the deletion, but it would not have stopped the underlying
// disagreement: the file actually on disk would still be spelled
// "LocalVolume.md" even though every intended name this program
// generates is lower-case, so the site's URLs, this program's own
// written-set bookkeeping and a plain `ls` would keep disagreeing about
// this page's name for as long as the stray old file existed. Removing
// the differently-cased file before writing fixes that at the source:
// write and prune end up agreeing on one canonical on-disk name per page
// -- the name this program actually intends -- instead of tolerating
// whatever case an old file, a rename or a manual copy happened to leave
// behind.
func resolveCaseCollisions(dir string, names []string) error {
	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return err
	}
	intended := make(map[string]bool, len(names))
	for _, n := range names {
		intended[n] = true
	}
	for _, path := range matches {
		base := filepath.Base(path)
		if intended[base] {
			continue // exact match already; an ordinary overwrite is fine
		}
		for _, n := range names {
			if strings.EqualFold(base, n) {
				if err := os.Remove(path); err != nil {
					return fmt.Errorf("remove differently-cased %s before writing %s: %w", path, n, err)
				}
				break
			}
		}
	}
	return nil
}

// generatedMarker is embedded in every page this program writes (see
// frontMatter and indexPage), so prune can tell its own previously
// generated output -- safe to delete once stale -- from a file it has no
// business touching: a hand-written page, or the pre-existing contents of
// a -out a typo pointed somewhere else entirely. It renders as an
// invisible HTML comment on the published site.
const generatedMarker = "<!-- splitapidocs: generated by `make docs-api`; a *.md file in this directory without this exact comment is left alone by its prune step, not deleted. -->"

// prune removes stale generated Markdown directly under dir after all writes
// succeed. Unmarked pages are kept and reported on warn so a mistyped output
// directory cannot cause unrelated pages to be deleted.
func prune(dir string, written map[string]bool, warn io.Writer) error {
	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return err
	}
	for _, path := range matches {
		if written[filepath.Base(path)] {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("prune: read %s: %w", path, err)
		}
		if !bytes.Contains(raw, []byte(generatedMarker)) {
			_, _ = fmt.Fprintf(warn, "splitapidocs: warning: %s was not written by this run and does not carry splitapidocs' generated-file marker; leaving it in place rather than pruning it\n", path)
			continue
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("prune stale %s: %w", path, err)
		}
	}
	return nil
}

// indexPage renders the API reference landing page, listing every kind
// this run actually split a page for -- so a CRD added or removed shows
// up on the landing page the same way it shows up as a new or missing
// per-kind file, instead of a hand-maintained list drifting out of sync
// with what the generator produced.
func indexPage(kinds []string, plurals map[string]string, version string) string {
	sorted := make([]string, len(kinds))
	copy(sorted, kinds)
	sort.Strings(sorted)

	var b strings.Builder
	b.WriteString("---\ntitle: API Reference\nweight: 4\n---\n")
	fmt.Fprintf(&b, "%s\n\n", generatedMarker)
	b.WriteString("## API Reference\n\n")
	fmt.Fprintf(&b, "Every kind this driver serves under the `localvolume.k8s.maxf.dev` CRD\n"+
		"group, generated from the Go API types in `api/%s` by `make\n"+
		"docs-api`. This documentation tracks the `main` branch: it may describe\n"+
		"fields that are not in any released version.\n\n", version)
	b.WriteString("The CRD group is this site's hostname, so each page below also answers to\n" +
		"the URL a manifest's own `apiVersion`/`kind` suggests: pasting a kind's\n" +
		"name, its `kubectl get` plural or its versioned form all land on the same\n" +
		"page -- e.g., for the first kind below,\n")
	fmt.Fprintf(&b, "`/%s`, `/%s` or `/%s/%s`.\n\n", sorted[0], plurals[sorted[0]], version, sorted[0])
	for _, kind := range sorted {
		fmt.Fprintf(&b, "- [%s](/docs/api/%s/)\n", kind, strings.ToLower(kind))
	}
	return b.String()
}

// section is one "#### Name" heading from the generated markdown, together
// with the lines up to (not including) the next "#### " heading, and the
// parents named under its own "_Appears in:_" list, if it has one.
type section struct {
	name    string
	lines   []string
	parents []string
}

// doc is the generated markdown, parsed enough to split: the kinds listed
// under "### Resource Types" (crd-ref-docs' own marker for a Resource
// Type, i.e. a type with a CRD, as opposed to a supporting type), every
// "#### " section in document order, and the API version the single
// package heading names.
type doc struct {
	kinds    []string
	version  string
	sections []section
	index    map[string]int
}

var (
	headingRE = regexp.MustCompile(`^#### (.+)$`)
	// listItemRE matches one "- [Name](#anchor)" markdown list item. It
	// does double duty as both the "### Resource Types" list matcher and
	// the "_Appears in:_" backlink matcher -- the two grammars are
	// identical -- so both call sites trim the line before matching it,
	// rather than one trimming and the other trusting the line has no
	// leading whitespace.
	listItemRE        = regexp.MustCompile(`^- \[(\w+)]\(#[^)]+\)$`)
	versionHeadingRE  = regexp.MustCompile(`(?m)^## \S+/(\S+)\s*$`)
	appearsInMarkerRE = regexp.MustCompile(`^_Appears in:_$`)
	anchorLinkRE      = regexp.MustCompile(`\(#([a-zA-Z0-9]+)\)`)
)

func parseDoc(raw string) (*doc, error) {
	lines := strings.Split(raw, "\n")
	d := &doc{index: map[string]int{}}

	vms := versionHeadingRE.FindAllStringSubmatch(raw, -1)
	if vms == nil {
		return nil, fmt.Errorf("found no \"## <group>/<version>\" heading; crd-ref-docs' output shape may have changed")
	}
	if len(vms) > 1 {
		versions := make([]string, len(vms))
		for i, m := range vms {
			versions[i] = m[1]
		}
		return nil, fmt.Errorf("found %d \"## <group>/<version>\" headings (%s); "+
			"splitapidocs assumes exactly one API version per generated document -- "+
			"a second version package (e.g. a new v1beta1) needs this program taught how "+
			"to keep versions apart before its output can be trusted", len(vms), strings.Join(versions, ", "))
	}
	d.version = vms[0][1]

	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "### Resource Types" {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			m := listItemRE.FindStringSubmatch(strings.TrimSpace(lines[j]))
			if m == nil {
				break
			}
			d.kinds = append(d.kinds, m[1])
		}
		break
	}
	if len(d.kinds) == 0 {
		return nil, fmt.Errorf("found no \"### Resource Types\" list; crd-ref-docs' output shape may have changed")
	}

	var cur *section
	for _, line := range lines {
		if m := headingRE.FindStringSubmatch(line); m != nil {
			if cur != nil {
				d.sections = append(d.sections, *cur)
			}
			cur = &section{name: m[1]}
		}
		if cur != nil {
			cur.lines = append(cur.lines, line)
		}
	}
	if cur != nil {
		d.sections = append(d.sections, *cur)
	}

	for idx := range d.sections {
		name := d.sections[idx].name
		if prev, ok := d.index[name]; ok {
			return nil, fmt.Errorf("found two \"#### %s\" sections (the first at position %d, another at %d); "+
				"splitapidocs' section index is last-wins, so this would silently attribute the wrong body to "+
				"%s's page -- crd-ref-docs' output shape may have changed, e.g. a second API version "+
				"redefining the same type name", name, prev, idx, name)
		}
		d.index[name] = idx
		lines := d.sections[idx].lines
		for i, l := range lines {
			if !appearsInMarkerRE.MatchString(strings.TrimSpace(l)) {
				continue
			}
			for j := i + 1; j < len(lines); j++ {
				m := listItemRE.FindStringSubmatch(strings.TrimSpace(lines[j]))
				if m == nil {
					break
				}
				d.sections[idx].parents = append(d.sections[idx].parents, m[1])
			}
			break
		}
	}

	for _, k := range d.kinds {
		if _, ok := d.index[k]; !ok {
			return nil, fmt.Errorf("\"### Resource Types\" lists %s but the doc has no \"#### %s\" section", k, k)
		}
	}
	return d, nil
}

// assignSections resolves every non-kind section to the kind (or kinds)
// whose page it belongs on, by walking "_Appears in:_" backlinks up to a
// Resource Type. See the package doc comment for why this has to be a
// graph walk rather than a position-based split, and for the naming-
// convention fallback for a backlink that names a pruned Status/Spec/List
// type with no section of its own.
//
// A section whose "_Appears in:_" list names more than one parent, where
// at least one resolves to a kind and at least one does not, still lands
// on the resolving parent's page.
// warn receives one line naming the section and which of its parents
// failed to resolve, so a genuinely dead backlink (a typo, or
// crd-ref-docs pruning a type this program still expects) is visible
// instead of indistinguishable from the intended pruned-Spec/Status/List
// case.
func (d *doc) assignSections(warn io.Writer) (map[string][]string, error) {
	isKind := make(map[string]bool, len(d.kinds))
	for _, k := range d.kinds {
		isKind[k] = true
	}

	memo := map[string]map[string]bool{}
	var resolve func(name string, seen map[string]bool) map[string]bool
	resolve = func(name string, seen map[string]bool) map[string]bool {
		if isKind[name] {
			return map[string]bool{name: true}
		}
		if r, ok := memo[name]; ok {
			return r
		}
		if seen[name] {
			return map[string]bool{}
		}
		nextSeen := make(map[string]bool, len(seen)+1)
		for k := range seen {
			nextSeen[k] = true
		}
		nextSeen[name] = true

		result := map[string]bool{}
		var parents []string
		if idx, ok := d.index[name]; ok {
			parents = d.sections[idx].parents
		}
		if len(parents) > 0 {
			for _, p := range parents {
				for k := range resolve(p, nextSeen) {
					result[k] = true
				}
			}
		}
		memo[name] = result
		return result
	}

	assigned := map[string][]string{}
	var unresolved []string
	for _, s := range d.sections {
		if isKind[s.name] {
			continue
		}
		ks := resolve(s.name, map[string]bool{})
		if len(ks) == 0 {
			unresolved = append(unresolved, s.name)
			continue
		}
		names := make([]string, 0, len(ks))
		for k := range ks {
			names = append(names, k)
		}
		sort.Strings(names)

		var dead []string
		for _, p := range s.parents {
			if len(resolve(p, map[string]bool{})) == 0 {
				dead = append(dead, p)
			}
		}
		if len(dead) > 0 {
			_, _ = fmt.Fprintf(warn, "splitapidocs: warning: %s's \"_Appears in:_\" backlink(s) to %s did not resolve to any Resource Type; %s still landed on %s\n",
				s.name, strings.Join(dead, ", "), s.name, strings.Join(names, ", "))
		}

		for _, k := range names {
			assigned[k] = append(assigned[k], s.name)
		}
	}
	if len(unresolved) > 0 {
		return nil, fmt.Errorf("could not attribute these generated sections to any CRD kind "+
			"(their \"_Appears in:_\" backlinks did not lead to a Resource Type): %s", strings.Join(unresolved, ", "))
	}
	return assigned, nil
}

// rewriteHeading replaces a section's leading "#### Name" line with the
// given prefix, so the kind's own section becomes a page-level "## Name"
// and the supporting types it pulls in become "### Name" underneath it.
func rewriteHeading(lines []string, prefix string) string {
	out := make([]string, len(lines))
	copy(out, lines)
	if len(out) > 0 {
		if m := headingRE.FindStringSubmatch(out[0]); m != nil {
			out[0] = prefix + m[1]
		}
	}
	return strings.Join(out, "\n")
}

// pageAnchors maps every section name in the generated document (as
// spelled there, e.g. "LocalVolumePoolSpec") to the kind page(s) whose
// body carries it: a kind's own name always maps to its own page, and
// every other section maps to whatever assignSections resolved it onto --
// more than one kind when a supporting type is shared, as QuotaMode is
// shared between LocalVolume and LocalVolumePool.
func pageAnchors(d *doc, assigned map[string][]string) map[string][]string {
	pages := map[string][]string{}
	for _, k := range d.kinds {
		pages[k] = append(pages[k], k)
	}
	for k, names := range assigned {
		for _, name := range names {
			pages[name] = append(pages[name], k)
		}
	}
	for name := range pages {
		sort.Strings(pages[name])
	}
	return pages
}

// rewriteAnchors rewrites every "(#anchor)" in a page's body whose target
// section landed on a page other than currentKind's into a cross-page
// site link "(/docs/api/<kind>/#anchor)", leaving an anchor whose target
// stayed on currentKind's own page untouched. When a shared section landed
// on more than one other page, it links to the alphabetically-first kind
// among them -- an arbitrary but deterministic choice, since Hugo has no
// way to point one anchor at two pages.
//
// An anchor that does not resolve to any "#### " section heading anywhere
// in the generated document at all is left untouched rather than failing
// the build. Splitting did not create that link and cannot make it worse:
// it was already a dead in-page anchor in crd-ref-docs' own single-page
// output, and this program only understands the "#### Name" section
// grammar -- it has no way to tell a genuine dead link (a typo, or a type
// crd-ref-docs pruned) from an anchor addressing something outside that
// grammar entirely. Passing it through preserves whatever crd-ref-docs
// emitted instead of inventing a cross-page address that has no basis in
// the section graph this program actually knows.
func rewriteAnchors(body, currentKind string, byAnchor map[string]string, pages map[string][]string) string {
	return anchorLinkRE.ReplaceAllStringFunc(body, func(match string) string {
		anchor := match[2 : len(match)-1]
		name, ok := byAnchor[strings.ToLower(anchor)]
		if !ok {
			return match
		}
		targets := pages[name]
		for _, k := range targets {
			if k == currentKind {
				return match
			}
		}
		if len(targets) == 0 {
			return match
		}
		return "(/docs/api/" + strings.ToLower(targets[0]) + "/#" + anchor + ")"
	})
}

func frontMatter(kind, plural, version string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "---\n")
	fmt.Fprintf(&b, "title: %s\n", kind)
	fmt.Fprintf(&b, "aliases:\n")
	fmt.Fprintf(&b, "  - \"/%s\"\n", kind)
	fmt.Fprintf(&b, "  - \"/%s\"\n", plural)
	fmt.Fprintf(&b, "  - \"/%s/%s\"\n", version, kind)
	fmt.Fprintf(&b, "---\n")
	fmt.Fprintf(&b, "%s\n", generatedMarker)
	return b.String()
}

// crdNames is the sliver of a CustomResourceDefinition this program reads:
// the Kind it serves and the plural the apiserver actually uses for it.
type crdNames struct {
	Spec struct {
		Names struct {
			Kind   string `json:"kind"`
			Plural string `json:"plural"`
		} `json:"names"`
	} `json:"spec"`
}

// loadPlurals reads every CRD manifest under dir and returns the real
// spec.names.plural for each spec.names.kind, so the caller can catch an
// irregular plural instead of guessing one that would 404.
func loadPlurals(dir string) (map[string]string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no CRD manifests found under %s", dir)
	}
	sort.Strings(matches)

	plurals := map[string]string{}
	for _, path := range matches {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var crd crdNames
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			return nil, fmt.Errorf("%s does not parse as YAML: %w", path, err)
		}
		if crd.Spec.Names.Kind == "" {
			continue
		}
		if crd.Spec.Names.Plural == "" {
			// An empty plural is not merely unhelpful the way a missing
			// kind is: frontMatter would alias this kind's page to "/"
			// -- the site's own home page -- silently hijacking it. Fail
			// the same way a missing kind does, naming the manifest so
			// the malformed input is easy to find.
			return nil, fmt.Errorf("%s declares spec.names.kind %q with an empty spec.names.plural", path, crd.Spec.Names.Kind)
		}
		plurals[crd.Spec.Names.Kind] = crd.Spec.Names.Plural
	}
	return plurals, nil
}
