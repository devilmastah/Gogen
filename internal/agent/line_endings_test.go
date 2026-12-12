package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertFileBytes(t *testing.T, dir, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, path))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s: got %q, want %q", path, got, want)
	}
}

func TestTextToolReadReplaceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	const raw = "\uFEFFα\r\n\tβ\r\nchar\rdata\nlast\r"
	const view = "α\n\tβ\nchar\rdata\nlast\r"
	writeTree(t, dir, map[string]string{"a.txt": raw})
	e := NewExecutor(dir)
	one, err := e.ReadFileRange("a.txt", 0, 0, "", false)
	if err != nil || one != view {
		t.Fatalf("read_file = %q, %v", one, err)
	}
	batch, err := e.ReadFiles([]string{"a.txt"})
	if err != nil || batch != "=== a.txt ===\n"+view {
		t.Fatalf("read_files = %q, %v", batch, err)
	}
	hit, err := e.ReadFileRange("a.txt", 0, 2, "^α$", false)
	if err != nil || !strings.HasSuffix(hit, "\nα\n\tβ") {
		t.Fatalf("regex read = %q, %v", hit, err)
	}
	data, err := e.ReadFileRawBytes("a.txt")
	if err != nil || string(data) != raw {
		t.Fatalf("raw read = %q, %v", data, err)
	}
	if _, err := e.ReplaceInFile("a.txt", one, strings.Replace(one, "β", "B", 1), false); err != nil {
		t.Fatal(err)
	}
	assertFileBytes(t, dir, "a.txt", strings.Replace(raw, "β", "B", 1))
}

func TestReplaceInFileLineEndings(t *testing.T) {
	for _, tc := range []struct {
		name, raw, search, replacement, want string
		all                                  bool
	}{
		{"CRLF checkout", "a\r\nb\r\n", "a\nb", "A\nB", "A\r\nB\r\n", false},
		{"LF checkout", "a\nb", "a\r\nb", "A\r\nB", "A\nB", false},
		{"replace all local", "a\r\nb\r\n---\na\nb\n", "a\nb", "x\ny", "x\r\ny\r\n---\nx\ny\n", true},
		{"several hits per line", "x x\r\nx x\n", "x", "a\nb", "a\r\nb a\r\nb\r\na\nb a\nb\n", true},
		{"mixed spanning body", "a\r\nb\nc\r\nd", "a\nb\nc", "1\n2\n3", "1\r\n2\n3\r\nd", false},
		{"unchanged suffix", "A\r\nB\nC\r\nD", "A\nB\nC\nD", "Z\nC\nD", "Z\nC\r\nD", false},
		{"last line inherits", "a\r\nb", "b", "b\nc", "a\r\nb\r\nc", false},
		{"remove break", "a\r\nb\r\nc", "\nb\n", "", "ac", false},
		{"add final newline", "a\r\nb", "b", "b\n", "a\r\nb\r\n", false},
		{"strip final newline", "a\r\nb\r\n", "b\n", "b", "a\r\nb", false},
		{"preserve BOM", "\uFEFFa\r\nb", "a\nb", "c\nd", "\uFEFFc\r\nd", false},
		{"bare CR", "a\rb\r\nc", "a\rb", "x\ry", "x\ry\r\nc", false},
		{"CSV field", "key,value\nnote,\"a\r\nb\"\nfruit,apple\n", "apple", "orange", "key,value\nnote,\"a\r\nb\"\nfruit,orange\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, map[string]string{"a.txt": tc.raw})
			if _, err := NewExecutor(dir).ReplaceInFile("a.txt", tc.search, tc.replacement, tc.all); err != nil {
				t.Fatal(err)
			}
			assertFileBytes(t, dir, "a.txt", tc.want)
		})
	}
}

func TestReplaceInFileLineEndingAmbiguity(t *testing.T) {
	dir := t.TempDir()
	const raw = "a\r\n\tb\r\n---\na\n\tb\n"
	writeTree(t, dir, map[string]string{"a.txt": raw})
	e := NewExecutor(dir)
	for search, want := range map[string]string{
		"a\n\tb": "appears 2 times", "a\r\n\tb": "appears 2 times",
		"a\n b": "not found", "a \n\tb": "not found", "\r": "not found",
	} {
		if _, err := e.ReplaceInFile("a.txt", search, "oops", false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("search %q: expected %q, got %v", search, want, err)
		}
		assertFileBytes(t, dir, "a.txt", raw)
	}
}

func TestPatchFileMixedEndings(t *testing.T) {
	for _, tc := range []struct{ name, raw, hunk, want string }{
		{"fuzzy relocation and context", "before\nA \t\r\nB\nC\r\nD",
			"@@ -1,3 +1,4 @@\n A\n-B\n+X\n+Y\n C\n", "before\nA \t\r\nX\nY\nC\r\nD"},
		{"two hunks", "a\r\nb\nc\r\nd\n",
			"@@ -1,0 +2,1 @@\n+new\n@@ -4 +5 @@\n-d\n+D\n", "a\r\nnew\r\nb\nc\r\nD\n"},
		{"equal context and insertion", "a\nb\r\nc\n",
			"@@ -1,3 +1,4 @@\n a\n+b\n b\n c\n", "a\nb\nb\r\nc\n"},
		{"BOM and EOF", "\uFEFFa\r\nb\nc",
			"@@ -1,3 +1,3 @@\n-a\n+A\n b\n c\n", "\uFEFFA\r\nb\nc"},
		{"edit unterminated EOF", "a\r\nb\nc", "@@ -3 +3 @@\n-c\n+C\n", "a\r\nb\nC"},
		{"explicit EOF", "a\r\nb", "@@ -2 +2 @@\n-b\n\\ No newline at end of file\n+B\n", "a\r\nB\r\n"},
		{"remove EOF", "a\r\nb\n", "@@ -2 +2 @@\n-b\n+B\n\\ No newline at end of file\n", "a\r\nB"},
		{"bare CR", "a\rb\r\nc\n", "@@ -1 +1 @@\n-a\rb\n+x\ry\n", "x\ry\r\nc\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, map[string]string{"a.txt": tc.raw})
			e := NewExecutor(dir)
			diff := "--- a/a.txt\n+++ b/a.txt\n" + tc.hunk
			for _, dry := range []bool{true, false} {
				if report, err := e.PatchFile(context.Background(), diff, dry, true); err != nil {
					t.Fatalf("%v: %s", err, report)
				}
				if dry {
					assertFileBytes(t, dir, "a.txt", tc.raw)
				}
			}
			assertFileBytes(t, dir, "a.txt", tc.want)
		})
	}
}

func TestNewFileLineEndings(t *testing.T) {
	dir := t.TempDir()
	e := NewExecutor(dir)
	if err := e.WriteFile("default.txt", "\uFEFFone\r\ntwo\r"); err != nil {
		t.Fatal(err)
	}
	assertFileBytes(t, dir, "default.txt", "\uFEFFone\ntwo\r")
	writeTree(t, dir, map[string]string{
		".editorconfig":        "root=true\n[*]\nend_of_line=lf\n[*.{txt,cmd}]\nend_of_line=crlf\n",
		"sub/.editorconfig":    "[*.txt]\nend_of_line=lf\n",
		"nested/.editorconfig": "root=true\n",
	})
	for path, want := range map[string]string{"x.txt": "a\r\nb", "sub/x.txt": "a\nb", "sub/x.cmd": "a\r\nb", "nested/x.txt": "a\nb"} {
		if err := e.WriteFile(path, "a\nb"); err != nil {
			t.Fatal(err)
		}
		assertFileBytes(t, dir, path, want)
	}
	diff := "--- /dev/null\n+++ b/create.cmd\n@@ -0,0 +1,2 @@\n+a\n+b\n"
	if report, err := e.PatchFile(context.Background(), diff, false, false); err != nil {
		t.Fatalf("%v: %s", err, report)
	}
	assertFileBytes(t, dir, "create.cmd", "a\r\nb\r\n")
}

func TestNewFileGitLineEndings(t *testing.T) {
	if _, ok := gitPath(); !ok {
		t.Skip("requires git check-attr")
	}
	dir := t.TempDir()
	runGitCmd(t, dir, "init")
	writeTree(t, dir, map[string]string{
		".gitattributes": "*.sh text eol=lf\n*.cmd text eol=crlf\n*.dat -text\n",
		".editorconfig":  "[*.sh]\nend_of_line=crlf\n",
	})
	e := NewExecutor(dir)
	for path, want := range map[string]string{"a.sh": "a\nb\n", "sub/a.cmd": "a\r\nb\r\n", "a.dat": "a\r\nb\n"} {
		if err := e.WriteFile(path, "a\r\nb\n"); err != nil {
			t.Fatal(err)
		}
		assertFileBytes(t, dir, path, want)
	}
}
