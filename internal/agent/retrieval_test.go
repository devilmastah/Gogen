package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gogen/internal/treesitter"
)

// Exercise the public tools on a disposable mixed-language workspace. No
// provider, persistent index, shell interpreter or language server is needed.
func TestRetrievalNavigation(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"pkg/api.go":     "package pkg\ntype Sender interface { Send() }\n",
		"pkg/local.go":   "package pkg\ntype Local struct{}\nfunc (l Local) Send() {}\n",
		"pkg/tcp.go":     "package pkg\ntype TCP struct{}\nfunc (t *TCP) Send() {}\n",
		"pkg/queue.go":   "package pkg\r\nfunc Dispatch[T Sender](s T) {\r\n // NotCalled()\r\n s.Send()\r\n}\r\n",
		"pkg/use.go":     "package pkg\nfunc Run() {\n Dispatch[Local](Local{})\n Dispatch (Local{})\n}\n",
		"pkg/other.go":   "package pkg\nfunc NotDispatch() {}\n",
		"pkg/rules.xyz":  "Dispatch(input)\n",
		"pkg/note.txt":   "see pkg/use.go\n",
		"other/extra.go": "package other\n// pkg/use.go\nfunc Other() { Dispatch() }\n",
		"other/note.txt": "see pkg/queue.go\n",
	})
	ctx := context.Background()
	e := NewExecutor(dir)
	tests := []struct {
		name string
		run  func() (string, error)
		want []string
		omit []string
	}{
		{"definition", func() (string, error) { return e.FindDefinition(ctx, "Dispatch", "pkg", "*.go") },
			[]string{"pkg/queue.go:2"}, nil},
		{"implementation candidates", func() (string, error) { return e.FindDefinition(ctx, "Send", "pkg", "*.go") },
			[]string{"pkg/local.go:3", "pkg/tcp.go:3"}, nil},
		{"references", func() (string, error) { return e.FindReferences(ctx, "Dispatch", "pkg", "") },
			[]string{"pkg/queue.go", "pkg/use.go", "pkg/rules.xyz"}, []string{"other/", "pkg/other.go"}},
		{"callers", func() (string, error) { return e.CallGraph(ctx, "Dispatch", "pkg", "", "callers") },
			[]string{"pkg/use.go:3", "pkg/use.go:4", "pkg/rules.xyz:1"}, []string{"other/", "pkg/other.go", "pkg/queue.go"}},
		{"callees", func() (string, error) { return e.CallGraph(ctx, "Dispatch", "pkg", "*.go", "callees") },
			[]string{"Send() at pkg/queue.go:4"}, []string{"NotCalled"}},
		{"impact scope", func() (string, error) { return e.CallGraph(ctx, "Dispatch", "pkg", "*.go", "impact") },
			[]string{"pkg/queue.go", "pkg/use.go"}, []string{"other/", "rules.xyz", "note.txt"}},
		{"impact mixed", func() (string, error) { return e.CallGraph(ctx, "Dispatch", "pkg", "", "impact") },
			[]string{"pkg/rules.xyz", "pkg/note.txt"}, []string{"other/"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.run()
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %q", want, out)
				}
			}
			for _, omit := range tc.omit {
				if strings.Contains(out, omit) {
					t.Errorf("unexpected %q in %q", omit, out)
				}
			}
		})
	}
}

func TestRetrievalMixedReferences(t *testing.T) {
	if !treesitter.ReferenceSearchSupported("main.go") {
		t.Skip("requires the Go grammar")
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"a.go":  "package a\n// Deliver()\nfunc Deliver() {}\n",
		"b.xyz": "Deliver()\n",
	})
	out, err := NewExecutor(dir).FindReferences(context.Background(), "Deliver", "", "")
	if err != nil || !strings.Contains(out, "b.xyz:1") || strings.Contains(out, "a.go:2") ||
		!strings.Contains(out, "AST") || !strings.Contains(out, "text") {
		t.Fatalf("expected syntax hits and labeled fallback, got %q, %v", out, err)
	}
}

func TestRetrievalJavaTypeReferences(t *testing.T) {
	t.Setenv("GOGEN_TREESITTER", "on")
	t.Setenv("GOGEN_TREESITTER_LANGS", "java")
	if !treesitter.ReferenceSearchSupported("Use.java") {
		t.Skip("requires the Java grammar")
	}
	dir := t.TempDir()
	const use = "class Use {\n  Widget field;\n  // Widget ignored\n  String name = \"Widget\";\n}\n"
	writeTree(t, dir, map[string]string{
		"Use.java":    use,
		"Widget.java": "class Widget {\n  Widget copy() { return this; }\n}\n",
		"Notes.java":  "class Notes { /* Widget */ int Widget$extra; String s = \"\"\"\nWidget\n\"\"\"; }\n",
	})
	e := NewExecutor(dir)
	ctx := context.Background()
	out, err := e.FindReferences(ctx, "Widget", "", "*.java")
	if err != nil || !strings.Contains(out, "[text] Use.java:2:") || strings.Count(out, "Widget.java:1:") != 1 ||
		!strings.Contains(out, "Widget.java:2:") || strings.Contains(out, "Use.java:3:") ||
		strings.Contains(out, "Use.java:4:") || strings.Contains(out, "Notes.java") {
		t.Fatalf("Java references: %s, %v", out, err)
	}
	impact, err := e.CallGraph(ctx, "Widget", "", "*.java", "impact")
	if err != nil || !strings.Contains(impact, "Direct dependents: 2\n  - Use.java\n  - Widget.java\n") {
		t.Fatalf("Java impact: %s, %v", impact, err)
	}
	// Read-only navigation must not broaden the uncapped rewrite query.
	if refs, err := treesitter.FindSymbolReferencesAll("Use.java", []byte(use), "Widget"); err != nil || len(refs) != 0 {
		t.Fatalf("unexpected rename spans: %v, %v", refs, err)
	}
}

func TestRetrievalDiscovery(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"src/a.go":           strings.Repeat("// token token token\n", 250),
		"src/z.go":           "package src\r\nfunc refreshAccessToken() {}\r\n",
		"src/vendor/b.go":    "func refreshAccessToken() {}",
		"src/.hidden.go":     "func refreshAccessToken() {}",
		"src/binary.go":      "\x00refreshAccessToken",
		"src/unrelated.md":   "refresh access token",
		"outside/another.go": "func refreshAccessToken() {}",
	})
	a := &Agent{Executor: NewExecutor(dir)}
	args := map[string]any{"mode": "keywords", "pattern": "where do we refresh the access token", "path": "src", "glob": "*.go"}
	run := func() string {
		t.Helper()
		out, err := handleSearchCode(context.Background(), a, args)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := run()
	if !strings.HasPrefix(out, "src/z.go:2:") || strings.Count(out, "src/a.go") > 1 || strings.Contains(out, "outside/") ||
		strings.Contains(out, "vendor") || strings.Contains(out, ".hidden") || strings.Contains(out, ".md") || strings.Contains(out, "binary") {
		t.Fatalf("wrong ranking or scope: %q", out)
	}
	if run() != out {
		t.Fatal("results changed without edits")
	}
	if err := os.Rename(filepath.Join(dir, "src/z.go"), filepath.Join(dir, "src/new.go")); err != nil {
		t.Fatal(err)
	}
	if out = run(); !strings.HasPrefix(out, "src/new.go:2:") || strings.Contains(out, "z.go") {
		t.Fatal(out)
	}
	writeTree(t, dir, map[string]string{"src/new.go": "package src\n"})
	if out = run(); strings.Contains(out, "new.go") {
		t.Fatalf("stale result after edit: %q", out)
	}
	// Move the remaining match out of scope to simulate removal.
	if err := os.Rename(filepath.Join(dir, "src/a.go"), filepath.Join(dir, "outside/a.go")); err != nil {
		t.Fatal(err)
	}
	if out = run(); !strings.HasPrefix(out, "No keyword matches") {
		t.Fatalf("stale result after removal: %q", out)
	}
}

func TestRetrievalKeywordLimits(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"credentials.json":  "HTTPClientTimeout",
		"package-lock.json": "HTTPClientTimeout",
		"key.pem":           "HTTPClientTimeout",
		"z.py":              "http_client\nTIMEOUT = 3",
		"client.go":         "func HTTPClientTimeout() {}",
	}
	for i := range 20 {
		files[fmt.Sprintf("f%02d.js", i)] = "const timeout = 100"
	}
	writeTree(t, dir, files)
	e := NewExecutor(dir)
	out, err := e.searchKeywords(context.Background(), "http client timeout", "", "")
	if err != nil || !strings.HasPrefix(out, "client.go:1:func HTTPClientTimeout() {}\nz.py:1:http_client\nf00.js:") ||
		!strings.Contains(out, "… truncated (top 12 of 22") || strings.Contains(out, "f10.js") {
		t.Fatalf("expected ranked, filtered top files: %q, %v", out, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.searchKeywords(ctx, "timeout", "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := e.searchKeywords(context.Background(), "timeout", "..", ""); err == nil {
		t.Fatal("accepted out-of-workspace scope")
	}
	for _, args := range []map[string]any{
		{"pattern": "  ", "mode": "keywords"},
		{"pattern": "token", "mode": "invalid"},
		{"pattern": "token", "mode": "keywords", "context_lines": 2},
		{"pattern": strings.Repeat("x", 1025), "mode": "keywords"},
	} {
		if _, err := handleSearchCode(context.Background(), &Agent{Executor: e}, args); err == nil {
			t.Errorf("expected validation error for %v", args)
		}
	}
}

func TestRetrievalWithoutExternalTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("GOGEN_TREESITTER", "off")
	writeTree(t, dir, map[string]string{
		"src/main.go":   "package main\nfunc Retry[T any](v T) {}\n",
		"src/other.go":  "package main\nfunc Use() { Retry(1) }\n",
		"src/notes.txt": "ÜBER_prüfen\n",
	})
	e := NewExecutor(dir)
	ctx := context.Background()
	if out, err := e.FindDefinition(ctx, "Retry", "src", "*.go"); err != nil || !strings.Contains(out, "src/main.go:2") {
		t.Fatalf("Go fallback definition: %q, %v", out, err)
	}
	if out, err := e.FindReferences(ctx, "Retry", "src", "*.go"); err != nil || !strings.Contains(out, "src/other.go") {
		t.Fatalf("Go fallback references: %q, %v", out, err)
	}
	if out, err := e.searchKeywords(ctx, "überPrüfen", "src", ""); err != nil || !strings.Contains(out, "src/notes.txt:1") {
		t.Fatalf("Unicode search: %q, %v", out, err)
	}
}

func BenchmarkRetrievalReferences(b *testing.B) {
	dir := b.TempDir()
	for i := range 80 {
		name := fmt.Sprintf("work%d", i)
		if i == 79 {
			name = "Target"
		}
		body := fmt.Sprintf("package p\nfunc %s() {\n%s}\n", name, strings.Repeat(" doWork()\n", 50))
		if err := os.WriteFile(filepath.Join(dir, name+".go"), []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	e := NewExecutor(dir)
	for b.Loop() {
		if out, err := e.FindReferences(context.Background(), "Target", "", "*.go"); err != nil || !strings.Contains(out, "Target.go") {
			b.Fatalf("missing reference: %s, %v", out, err)
		}
	}
}
