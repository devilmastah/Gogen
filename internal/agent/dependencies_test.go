package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTree creates files (path -> content) under dir, creating parents.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestImpactWorkspaceRelativeGlob(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"pkg/src/api.go":       "package src\nfunc Target() {}\n",
		"pkg/src/note.go":      "package src\n// see pkg/src/api.go\n",
		"pkg/src/note.txt":     "see pkg/src/api.go\n",
		"pkg/pkg/src/wrong.go": "package src\n// see pkg/src/api.go\n",
		"other/src/out.go":     "package src\n// see pkg/src/api.go\n",
	})
	run := func() string {
		t.Helper()
		out, err := NewExecutor(dir).CallGraph(context.Background(), "Target", "pkg", "pkg/src/*.go", "impact")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	normal := run()
	t.Setenv("PATH", dir)
	withoutRG := run()
	if !strings.Contains(withoutRG, "Direct dependents: 1\n  - pkg/src/api.go\n") ||
		!strings.Contains(withoutRG, "Indirect dependents: 1 ") || !strings.Contains(withoutRG, "  - pkg/src/note.go\n") {
		t.Fatalf("incorrect workspace-relative impact scope: %s", withoutRG)
	}
	if normal != withoutRG {
		t.Fatalf("impact differs with normal PATH:\n%s\nwithout ripgrep:\n%s", normal, withoutRG)
	}
}

// TestFindIndirectDependents pins the structured-search fix: indirect
// dependents are files that reference a direct dependent's PATH. The previous
// implementation parsed SearchCode's context-free output as
// "path:line:content", but that mode renders hits grouped (a bare path line,
// then "line:content" lines), so no line parsed and the list was always empty.
func TestFindIndirectDependents(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"app/main.go":     "package app\n",
		"app/notes.txt":   "see app/main.go for the entry point\n",
		"other/unrelated": "nothing to see\n",
	})
	e := NewExecutor(dir)
	got, partial, err := e.findIndirectDependents(context.Background(), []string{"app/main.go"}, "", "")
	if err != nil || partial {
		t.Fatalf("unexpected partial=%t, err=%v", partial, err)
	}
	if len(got) != 1 || got[0] != "app/notes.txt" {
		t.Fatalf("indirect dependents = %#v, want [app/notes.txt]", got)
	}
}

// TestFindIndirectDependentsSkipsDirectDependents: a file that IS a direct
// dependent is not also reported as an indirect one.
func TestFindIndirectDependentsSkipsDirectDependents(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"app/main.go":  "package app\n// app/main.go\n",
		"app/util.txt": "app/main.go\n",
	})
	e := NewExecutor(dir)
	got, partial, err := e.findIndirectDependents(context.Background(), []string{"app/main.go"}, "", "")
	if err != nil || partial {
		t.Fatalf("unexpected partial=%t, err=%v", partial, err)
	}
	if len(got) != 1 || got[0] != "app/util.txt" {
		t.Fatalf("indirect dependents = %#v, want [app/util.txt]", got)
	}
}

// TestFindDefinitionTextKeepsPaths pins the other half of the same fix: the
// text fallback used to keep only the matching "line:content" lines from the
// grouped rendering, so every hit came back without a file path.
func TestFindDefinitionTextKeepsPaths(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"pkg/a.go": "package pkg\n\nfunc Target() {}\n",
	})
	e := NewExecutor(dir)
	defs, err := e.findDefinitionText(context.Background(), "", "", "Target")
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 {
		t.Fatalf("defs = %#v, want one hit", defs)
	}
	if want := "pkg/a.go:3:"; len(defs[0]) < len(want) || defs[0][:len(want)] != want {
		t.Fatalf("definition = %q, want it to start with %q", defs[0], want)
	}
}
