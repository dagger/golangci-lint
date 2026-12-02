package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestEmbedInputs(t *testing.T) {
	data := []byte("package example\n" +
		"//go:test:include test-only.txt\n" +
		"//go:generate:include generator-only.txt\n" +
		"//go:generate go -C ../other run .\n" +
		"// go:embed ignored.txt\n" +
		"//go:embedded ignored-too.txt\n" +
		"/* go:embed ignored-block.txt */\n" +
		"//go:embed assets/*.txt all:hidden \"space name.txt\" `raw name.txt`\n" +
		"var assets string\n")
	directives, err := goDirectivesInFile("pkg/embed_test.go", data)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, directive := range directives {
		patterns, err := directive.includePatterns()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, patterns...)
	}
	want := []string{"pkg/assets/*.txt", "pkg/hidden", "pkg/space name.txt", "pkg/raw name.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestInvalidEmbedQuote(t *testing.T) {
	_, err := (goDirective{position: "main.go:2:1", comment: `//go:embed "unterminated`}).includePatterns()
	if err == nil || !strings.Contains(err.Error(), "main.go:2:1") {
		t.Fatalf("expected error with source position, got %v", err)
	}
}

// A file is read as go/build reads it: imports that don't parse fail the
// module, and a syntax error after them is left for the linter to report.
func TestOnlyUnparsableImportsFailAModule(t *testing.T) {
	root := fixture(t, map[string]string{
		"body/go.mod":     "module example.com/body\n",
		"body/main.go":    "package body\n//go:embed a.txt\nvar a string\nfunc {\n",
		"imports/go.mod":  "module example.com/imports\n",
		"imports/a.go":    "package imports\nimport {\n",
		"imports/b/b.go":  "package b\nimport {\n",
		"imports/main.go": "package imports\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	includes, err := index.includesFor("body")
	if err != nil || !slices.Contains(includes, "body/a.txt") {
		t.Fatalf("body: got %v, %v, want body/a.txt among them", includes, err)
	}
	_, err = index.includesFor("imports")
	if err == nil || !strings.HasPrefix(err.Error(), "imports/a.go:2:") {
		t.Fatalf("imports: got %v, want the error of the first file that doesn't parse", err)
	}
}

func TestModuleIsolationAndTransitiveReplaces(t *testing.T) {
	root := fixture(t, map[string]string{
		"app/go.mod":         "module example.com/app\nreplace example.com/lib => ../lib\n",
		"app/main.go":        "package app\n//go:embed app.txt\nvar data string\n",
		"app/nested/go.mod":  "module example.com/nested\n",
		"app/nested/main.go": "package nested\n//go:embed nested-only.txt\nvar data string\n",
		"lib/go.mod":         "module example.com/lib\nreplace example.com/leaf => ../leaf\n",
		"lib/main.go":        "package lib\n//go:embed lib.txt\nvar data string\n",
		"leaf/go.mod":        "module example.com/leaf\nreplace example.com/app => ../app\n",
		"leaf/main.go":       "package leaf\n//go:embed leaf.txt\nvar data string\n",
		"unrelated/go.mod":   "module example.com/unrelated\n",
		"unrelated/main.go":  "package unrelated\n//go:embed unrelated.txt\nvar data string\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := index.includesFor("app")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"app/app.txt", "lib/lib.txt", "leaf/leaf.txt", "app/**/go.mod", "app/**/*.cc"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	for _, unwanted := range []string{"app/nested/nested-only.txt", "unrelated/unrelated.txt"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("another module's directive leaked into app: %s", unwanted)
		}
	}
	seen := map[string]bool{}
	for _, pattern := range got {
		if seen[pattern] {
			t.Errorf("duplicate pattern after replacement cycle: %s", pattern)
		}
		seen[pattern] = true
	}
}

func TestMissingLocalReplace(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod": "module example.com/app\nreplace example.com/missing => ./missing\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = index.includesFor(".")
	if err == nil || !strings.Contains(err.Error(), "local replace target: ./missing") {
		t.Fatalf("expected missing replace error, got %v", err)
	}
}

func TestRunWritesRootAndNestedModules(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":        "module example.com/root\n",
		"nested/go.mod": "module example.com/nested\n",
	})
	output := t.TempDir()
	if err := run([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"_root_.inc": "go.mod\n", "nested.inc": "nested/go.mod\n"} {
		data, err := os.ReadFile(filepath.Join(output, name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), want) {
			t.Errorf("%s missing %q", name, want)
		}
	}
	for name, want := range map[string]string{"_root_.exc": "nested/**\n", "nested.exc": "\n"} {
		data, err := os.ReadFile(filepath.Join(output, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Errorf("%s is %q, want %q", name, data, want)
		}
	}
}

func TestNestedModulesAreExcludedUnlessLinted(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":                 "module example.com/root\nreplace example.com/lib => ./lib\nreplace example.com/held => ./holder/held\n",
		"main.go":                "package root\n",
		"lib/go.mod":             "module example.com/lib\n",
		"lib/lib.go":             "package lib\n",
		"tools/go.mod":           "module example.com/tools\n",
		"tools/main.go":          "package tools\n",
		"tools/inner/go.mod":     "module example.com/inner\n",
		"tools/inner/inner.go":   "package inner\n",
		"holder/go.mod":          "module example.com/holder\n",
		"holder/holder.go":       "package holder\n",
		"holder/held/go.mod":     "module example.com/held\n",
		"holder/held/held.go":    "package held\n",
		"holder/other/go.mod":    "module example.com/other\n",
		"holder/other/other.go":  "package other\n",
		"sibling/go.mod":         "module example.com/sibling\n",
		"sibling/sibling.go":     "package sibling\n",
		"sibling/deeper/go.mod":  "module example.com/deeper\n",
		"sibling/deeper/deep.go": "package deeper\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	for module, want := range map[string][]string{
		// A replacement stays, and so does a module that holds one: leaving
		// it out would take the replacement with it. A module nested in an
		// excluded one is not listed again.
		".": {"holder/other/**", "sibling/**", "tools/**"},
		// A module's own nested modules go; the modules beside it are not in
		// what it mounts.
		"sibling": {"sibling/deeper/**"},
		"lib":     nil,
	} {
		_, got, err := index.inputsFor(module)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("excludes of %q are %v, want %v", module, got, want)
		}
	}
}

func TestGoWorkModulesAreNotExcluded(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":              "module example.com/root\n",
		"go.work":             "go 1.25\n\nuse (\n\t.\n\t./member\n)\n\nreplace example.com/pinned => ./pinned\n",
		"main.go":             "package root\n",
		"member/go.mod":       "module example.com/member\n\nreplace example.com/helper => ../helper\n",
		"member/member.go":    "package member\n",
		"member/deep/go.mod":  "module example.com/deep\n",
		"member/deep/deep.go": "package deep\n",
		"helper/go.mod":       "module example.com/helper\n",
		"helper/helper.go":    "package helper\n",
		"pinned/go.mod":       "module example.com/pinned\n",
		"pinned/pinned.go":    "package pinned\n",
		"other/go.mod":        "module example.com/other\n",
		"other/other.go":      "package other\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	// The root's go.work names a member and a replacement, and the member
	// replaces a module of its own: Go loads all of them from the mounted
	// source, so none is left out. The modules the go.work doesn't name are.
	includes, excludes, err := index.inputsFor(".")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"member/deep/**", "other/**"}; !slices.Equal(excludes, want) {
		t.Errorf("excludes of the root are %v, want %v", excludes, want)
	}
	for _, want := range []string{"go.work", "member/go.mod", "helper/go.mod", "pinned/go.mod"} {
		if !slices.Contains(includes, want) {
			t.Errorf("includes of the root lack %q: %v", want, includes)
		}
	}
	// A member linted on its own reads its own closure, not the workspace's.
	if _, excludes, err = index.inputsFor("member"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"member/deep/**"}; !slices.Equal(excludes, want) {
		t.Errorf("excludes of the member are %v, want %v", excludes, want)
	}
}

func TestOnlyTheLintedModulesGoWorkIsRead(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":      "module example.com/root\n\nreplace example.com/lib => ./lib\n",
		"main.go":     "package root\n",
		"lib/go.mod":  "module example.com/lib\n",
		"lib/lib.go":  "package lib\n",
		"lib/go.work": "go 1.25\n\nuse (\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	// Go runs in the root, so it never reads the go.work of the module the
	// root replaces, even if that is malformed.
	if _, _, err := index.inputsFor("."); err != nil {
		t.Fatalf("the root's inputs depend on a replaced module's go.work: %v", err)
	}
	// Linted on its own, the module's own go.work is the one Go reads.
	if _, _, err := index.inputsFor("lib"); err == nil || !strings.Contains(err.Error(), "lib/go.work") {
		t.Fatalf("expected an error naming the go.work, got %v", err)
	}
}

func TestAnAncestorsGoWorkIsFollowedWhenTheModuleReplacesIt(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":             "module example.com/root\n",
		"go.work":            "go 1.25\n\nuse (\n\t.\n\t./member\n\t./sibling\n)\n",
		"main.go":            "package root\n",
		"member/go.mod":      "module example.com/member\n\nreplace example.com/root => ..\n",
		"member/member.go":   "package member\n",
		"sibling/go.mod":     "module example.com/sibling\n",
		"sibling/sibling.go": "package sibling\n",
		"lone/go.mod":        "module example.com/lone\n",
		"lone/lone.go":       "package lone\n",
		"other/go.mod":       "module example.com/other\n",
		"other/other.go":     "package other\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	// The member's source mounts the root's go.work, because the root is in
	// what it needs. Go finds that go.work from the member's directory, and
	// loads every module it names.
	includes, excludes, err := index.inputsFor("member")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"lone/**", "other/**"}; !slices.Equal(excludes, want) {
		t.Errorf("excludes of the member are %v, want %v", excludes, want)
	}
	if !slices.Contains(includes, "sibling/go.mod") {
		t.Errorf("includes of the member lack the sibling the go.work names: %v", includes)
	}
	// A module that does not need the root has none of its go.work mounted.
	includes, excludes, err = index.inputsFor("lone")
	if err != nil {
		t.Fatal(err)
	}
	if len(excludes) != 0 || slices.Contains(includes, "sibling/go.mod") {
		t.Errorf("a module that does not need the root reads its go.work: includes %v, excludes %v", includes, excludes)
	}
}

func TestOnlyTheGoWorkGoFindsIsMounted(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":             "module example.com/root\n",
		"go.work":            "go 1.25\n\nuse (\n\t.\n\t./mid\n\t./mid/child\n)\n",
		"go.work.sum":        "\n",
		"main.go":            "package root\n",
		"mid/go.mod":         "module example.com/mid\n",
		"mid/go.work":        "go 1.25\n\nuse .\n",
		"mid/go.work.sum":    "\n",
		"mid/mid.go":         "package mid\n",
		"mid/child/go.mod":   "module example.com/mid/child\n\nreplace example.com/root => ../..\n",
		"mid/child/child.go": "package child\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	// The child's directory finds the root's go.work, the nearest one its
	// source holds. That workspace names mid, whose own go.work, for working on
	// mid alone, Go would find first from the child: so it is not mounted.
	includes, excludes, err := index.inputsFor("mid/child")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"go.work", "go.work.sum", "mid/go.mod"} {
		if !slices.Contains(includes, want) {
			t.Errorf("includes of the child lack %q: %v", want, includes)
		}
	}
	for _, unwanted := range []string{"mid/go.work", "mid/go.work.sum"} {
		if slices.Contains(includes, unwanted) {
			t.Errorf("includes of the child hold %q, a go.work Go would find first: %v", unwanted, includes)
		}
	}
	if len(excludes) != 0 {
		t.Errorf("excludes of the child are %v, want none", excludes)
	}
	// A module with a go.work of its own, and no way to the root, mounts that one.
	includes, _, err = index.inputsFor("mid")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(includes, "mid/go.work") || slices.Contains(includes, "go.work") {
		t.Errorf("includes of mid are not those of its own go.work: %v", includes)
	}
}

func TestGoWorkNamingNoModuleIsAnError(t *testing.T) {
	root := fixture(t, map[string]string{
		"go.mod":  "module example.com/root\n",
		"go.work": "go 1.25\n\nuse ./missing\n",
		"main.go": "package root\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := index.inputsFor("."); err == nil || !strings.Contains(err.Error(), "no Go module found for go.work target: ./missing") {
		t.Fatalf("expected an error naming the target, got %v", err)
	}
}

func TestRunRecordsAModulesError(t *testing.T) {
	root := fixture(t, map[string]string{
		"good/go.mod": "module example.com/good\n",
		"bad/go.mod":  "module example.com/bad\n",
		"bad/bad.go":  "package bad\n\nimport {\n",
	})
	output := t.TempDir()
	if err := run([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(output, "good.inc")); err != nil {
		t.Errorf("a module beside a broken one has no includes: %v", err)
	}
	if _, err := os.Stat(filepath.Join(output, "bad.inc")); !os.IsNotExist(err) {
		t.Errorf("a broken module has includes: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(output, "bad.err"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "bad/bad.go:3") {
		t.Errorf("error does not say where: %s", data)
	}
}

func TestRunRequiresOutput(t *testing.T) {
	if err := run(nil); err == nil || !strings.Contains(err.Error(), "--output-dir is required") {
		t.Fatalf("expected missing output error, got %v", err)
	}
}
