package ioutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// countTransient returns a transient predicate that reports true for the first
// n calls, so a retry loop can be driven deterministically.
func countTransient(n int, calls *int) func(error) bool {
	return func(error) bool {
		*calls++
		return *calls <= n
	}
}

// TestReadFileRetrySucceedsAfterTransientError pins the loop's reason to exist:
// a read that fails while the file is momentarily unavailable (the target of a
// concurrent temp-file replace) is retried and succeeds once the file appears.
func TestReadFileRetrySucceedsAfterTransientError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")

	const delay = 50 * time.Millisecond
	calls := 0
	// Publish the file from the transient predicate: that runs synchronously
	// between the failed first attempt and the retry, which is exactly the
	// window a concurrent temp-file replace covers. The old goroutine+sleep
	// version assumed the writer would win a scheduling race against the
	// first backoff; under a loaded -race suite it regularly did not, so the
	// second attempt failed too and the test reported calls=2.
	transient := func(error) bool {
		calls++
		if calls == 1 {
			if err := os.WriteFile(path, []byte(`{"ok":true}`), 0o600); err != nil {
				t.Fatalf("write retry target: %v", err)
			}
		}
		return true
	}
	data, err := readFileRetryWith(path, 8, delay, transient)
	if err != nil {
		t.Fatalf("readFileRetryWith: %v (calls=%d)", err, calls)
	}
	if string(data) != `{"ok":true}` {
		t.Fatalf("data = %q", data)
	}
	if calls != 1 {
		t.Fatalf("transient calls = %d, want 1 (first attempt failed, second succeeded)", calls)
	}
}

// TestReadFileRetryGivesUpAndReturnsLastError pins the bound: a file that never
// appears is read at most `attempts` times and the underlying error is returned
// unchanged (so callers keep their os.IsNotExist / errors.Is behavior). The
// predicate is consulted once per *retryable* failure, i.e. attempts-1 times:
// the last attempt returns its error without asking for another retry.
func TestReadFileRetryGivesUpAndReturnsLastError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")

	const delay = time.Millisecond
	calls := 0
	start := time.Now()
	_, err := readFileRetryWith(path, 3, delay, countTransient(100, &calls))
	if err == nil {
		t.Fatal("expected an error for a missing file")
	}
	if !os.IsNotExist(err) {
		t.Fatalf("err = %v, want IsNotExist preserved", err)
	}
	if calls != 2 {
		t.Fatalf("transient calls = %d, want 2 (attempts-1 retryable failures)", calls)
	}
	// Two backoffs were slept (delay, 2*delay); assert a loose lower bound so
	// the check cannot flake on a loaded machine.
	if elapsed := time.Since(start); elapsed < 2*delay {
		t.Fatalf("elapsed = %v, want at least two backoff sleeps (%v)", elapsed, 3*delay)
	}
}

// TestReadFileRetryDoesNotRetryNonTransientError pins that a real error is not
// delayed: the predicate is consulted once and the loop returns immediately.
func TestReadFileRetryDoesNotRetryNonTransientError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")

	calls := 0
	start := time.Now()
	_, err := readFileRetryWith(path, 8, time.Second, countTransient(0, &calls))
	if err == nil {
		t.Fatal("expected an error for a missing file")
	}
	if calls != 1 {
		t.Fatalf("transient calls = %d, want 1 (no retry for a non-transient error)", calls)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("non-transient error waited %v, want an immediate return", elapsed)
	}
}

// TestReadFileRetryReadsNormally pins the production entry point: on this
// platform (and for a healthy file) it is a single plain read.
func TestReadFileRetryReadsNormally(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := ReadFileRetry(path)
	if err != nil {
		t.Fatalf("ReadFileRetry: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("data = %q, want hello", data)
	}
	if _, err := ReadFileRetry(filepath.Join(t.TempDir(), "nope")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file err = %v, want ErrNotExist", err)
	}
}

// renameBlockedByDir prepares a rename source and a target that refuses the
// rename on every platform: a non-empty directory cannot be replaced by a file.
// Removing the directory is what lets a retry attempt succeed, the way a reader
// closing its handle does on Windows.
func renameBlockedByDir(t *testing.T) (src, dst string) {
	t.Helper()
	dir := t.TempDir()
	src = filepath.Join(dir, "publish")
	dst = filepath.Join(dir, "store.json")
	if err := os.WriteFile(src, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dst, "blocker"), 0o755); err != nil {
		t.Fatalf("block the target: %v", err)
	}
	return src, dst
}

// TestRenameFileRetrySucceedsAfterTransientError pins the writer's half of the
// Windows sharing race ReadFileRetry covers for readers: a rename refused while
// the target is briefly unavailable is retried and succeeds once it clears.
func TestRenameFileRetrySucceedsAfterTransientError(t *testing.T) {
	src, dst := renameBlockedByDir(t)

	const delay = 50 * time.Millisecond
	calls := 0
	// Clear the obstacle from the transient predicate: that runs synchronously
	// between the failed first attempt and the retry, which is exactly the
	// window a concurrent reader closing its handle covers.
	transient := func(error) bool {
		calls++
		if calls == 1 {
			if err := os.RemoveAll(dst); err != nil {
				t.Fatalf("clear rename target: %v", err)
			}
		}
		return true
	}
	if err := renameFileRetryWith(src, dst, 8, delay, transient); err != nil {
		t.Fatalf("renameFileRetryWith: %v (calls=%d)", err, calls)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read renamed target: %v", err)
	}
	if string(data) != `{"ok":true}` {
		t.Fatalf("target content = %q", data)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source still present after rename: %v", err)
	}
	if calls != 1 {
		t.Fatalf("transient calls = %d, want 1 (first attempt failed, second succeeded)", calls)
	}
}

// TestRenameFileRetryGivesUpAndReturnsLastError pins the bound: a rename that
// is never allowed through is attempted at most `attempts` times and the
// underlying error is returned unchanged, so callers keep their error handling.
func TestRenameFileRetryGivesUpAndReturnsLastError(t *testing.T) {
	src, dst := renameBlockedByDir(t)

	const delay = time.Millisecond
	calls := 0
	start := time.Now()
	err := renameFileRetryWith(src, dst, 3, delay, countTransient(100, &calls))
	if err == nil {
		t.Fatal("expected an error when the target never becomes replaceable")
	}
	if calls != 2 {
		t.Fatalf("transient calls = %d, want 2 (attempts-1 retryable failures)", calls)
	}
	if elapsed := time.Since(start); elapsed < 2*delay {
		t.Fatalf("elapsed = %v, want at least two backoff sleeps (%v)", elapsed, 3*delay)
	}
	// The failed publish must leave both sides intact for the caller's cleanup.
	if _, statErr := os.Stat(src); statErr != nil {
		t.Fatalf("source lost on a failed rename: %v", statErr)
	}
}

// TestRenameFileRetryDoesNotRetryNonTransientError pins that a real error is not
// delayed: the predicate is consulted once and the loop returns immediately.
func TestRenameFileRetryDoesNotRetryNonTransientError(t *testing.T) {
	src, dst := renameBlockedByDir(t)

	calls := 0
	start := time.Now()
	if err := renameFileRetryWith(src, dst, 8, time.Second, countTransient(0, &calls)); err == nil {
		t.Fatal("expected an error")
	}
	if calls != 1 {
		t.Fatalf("transient calls = %d, want 1 (no retry for a non-transient error)", calls)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("non-transient error waited %v, want an immediate return", elapsed)
	}
}

// TestRenameFileRetryRenamesNormally pins the production entry point: on this
// platform (and against a free target) it is a single plain rename.
func TestRenameFileRetryRenamesNormally(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "publish")
	dst := filepath.Join(dir, "store.json")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renameFileRetry(src, dst); err != nil {
		t.Fatalf("renameFileRetry: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "hello" {
		t.Fatalf("target = %q, %v", data, err)
	}
}
