// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestRealXFSNamingConventionCoversEveryLinuxOnlyTest makes the
// TestRealXFS* naming convention self-enforcing instead of a comment
// enforced by nothing -- the exact trap flagged when
// choosing Makefile option (b) over (a) in the first place.
func TestRealXFSNamingConventionCoversEveryLinuxOnlyTest(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed; cannot locate this package's own directory")
	}
	dir := filepath.Dir(thisFile)

	files, err := filepath.Glob(filepath.Join(dir, "*_linux_test.go"))
	if err != nil {
		t.Fatalf("globbing %s/*_linux_test.go: %v", dir, err)
	}
	if len(files) == 0 {
		t.Fatalf("found no *_linux_test.go files under %s -- the glob itself is broken, "+
			"which would silently defeat this guard entirely", dir)
	}

	var checked int
	fset := token.NewFileSet()
	for _, file := range files {
		astFile, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", file, err)
		}
		for _, decl := range astFile.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			if !isPlainTestSignature(fn) {
				// e.g. TestMain(m *testing.M), or a non-test helper that
				// merely happens to start with "Test".
				continue
			}
			checked++
			if !strings.HasPrefix(fn.Name.Name, "TestRealXFS") {
				t.Errorf("%s: %s is skipped by make test-integration's -run '^TestRealXFS' filter", filepath.Base(file), fn.Name.Name)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("found %d *_linux_test.go file(s) but zero top-level test functions in "+
			"them -- either this guard's AST matching is broken, or every real-XFS test "+
			"has been removed", len(files))
	}
	t.Logf("checked %d top-level test function(s) across %d linux-tagged file(s)",
		checked, len(files))
}

// isPlainTestSignature reports whether fn has the standard
// func(t *testing.T) shape `go test` itself recognises as a test --
// exactly one parameter, pointer to testing.T. This is what excludes
// TestMain(m *testing.M) and any helper that merely starts with "Test".
func isPlainTestSignature(fn *ast.FuncDecl) bool {
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 1 {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	return pkgIdent.Name == "testing" && sel.Sel.Name == "T"
}
