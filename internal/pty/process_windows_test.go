//go:build windows

package pty

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestWindowsTerminalSubmitsLine(t *testing.T) {
	for _, tc := range []struct {
		shell string
		args  []string
		line  string
	}{
		{"cmd.exe", []string{"/d", "/q"}, `echo terminal-^ok`},
		{"powershell.exe", []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "-"}, `Write-Output ('terminal-' + 'ok')`},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			if _, err := exec.LookPath(tc.shell); err != nil {
				t.Skipf("%s not available", tc.shell)
			}
			s, err := Start(Options{Shell: tc.shell, Args: tc.args, Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			result, err := s.Send(tc.line, true, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			out := result.Output
			deadline := time.Now().Add(4 * time.Second)
			for !strings.Contains(out, "terminal-ok") && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
				more, _ := s.Read()
				out += more
			}
			if !strings.Contains(out, "terminal-ok") {
				t.Fatalf("submitted line did not produce output: %q", out)
			}
		})
	}
}
