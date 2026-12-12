//go:build windows

package ioutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestWriteFileAtomicRetriesRenameBlockedByOpenHandle reproduces the Windows CI
// failure end to end. A reader that has the target open blocks the publish
// rename (syscall.Open maps to CreateFile with FILE_SHARE_READ|FILE_SHARE_WRITE
// only — no FILE_SHARE_DELETE), so without a retry the write is lost:
//
//	automation …: record finish: rename …automations.json: Access is denied.
//	… last_run_status = running, want completed
//
// The handle is released a few milliseconds in, so the retry budget rides it
// out and the new content lands. Windows-only: the sharing semantics (and
// syscall.Open) do not exist elsewhere, so the cross-platform loop tests drive
// renameFileRetryWith with an injected predicate instead.
func TestWriteFileAtomicRetriesRenameBlockedByOpenHandle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automations.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	fd, err := syscall.Open(path, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("hold the target open: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = syscall.CloseHandle(fd)
		close(released)
	}()

	err = WriteFileAtomic(path, []byte("new"), 0o600)
	<-released
	if err != nil {
		t.Fatalf("WriteFileAtomic with the target briefly open: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(data) != "new" {
		t.Fatalf("content = %q, want the published body", data)
	}
}
