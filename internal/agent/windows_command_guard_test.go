package agent

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

// All examples are strings passed to policy checks only. Never launch them.
func TestWindowsCommandRisk(t *testing.T) {
	for _, command := range []string{
		`Remove-Item -LiteralPath '.\out' -Force -Recurse`,
		`pwsh -NoProfile -Command 'Get-ChildItem . | Remove-Item -Force'`,
		`powershell.exe -NonInteractive -Command "ri .\out"`,
		`powershell -NoProfile "Remove-Item build"`,
		`powershell -c "rm build"`,
		`cmd /d /c powershell.exe -ExecutionPolicy RemoteSigned -Command "Remove-Item out"`,
		`cmd /c"del output.txt"`,
		`cmd.exe //d //c del report.txt`,
		`pwsh -c 'git restore .'`,
		`rm notes.txt`,
		`Get-ChildItem | Microsoft.PowerShell.Management\Remove-Item`,
		`[System.IO.Directory]::Delete('out', $true)`,
		`Clear-Content report.txt`,
		`cmd.exe /d /s /c "DeL /s /q .\out\*"`,
		`if exist "old data" rd /s /q "old data"`,
		`dir && erase notes.txt`,
		"echo before\r\n@rmdir /s /q build",
		`rm -fr build`, `rm -f -r build`, `rm *.log`, `rm 'C:\out.txt'`,
		`cmd /c format X:`, `diskpart /s example.txt`, `Clear-Disk -Number 9`,
		`Remove-Partition -DriveLetter X`, `Format-Volume -DriveLetter X`,
		`REG.EXE DELETE HKCU\Example /f`, `robocopy src dst /MIR`,
		`"C:\Windows\System32\robocopy.exe" src dst /purge`,
		`powershell.exe -NoProfile -EncodedCommand placeholder`,
		`git reset --hard HEAD`, `git -C "working copy" clean -fdx`, `git restore .`,
	} {
		if windowsCommandRisk(command) == "" {
			t.Errorf("expected review for %q", command)
		}
	}
	for _, command := range []string{
		`cmd /d /c dir`, `cmd.exe //d //c dir`, `powershell -NoProfile -Command 'Get-Location'`,
		`pwsh -c "Get-Help Remove-Item"`, `Get-ChildItem | Format-Table`,
		`rg -c "del"`, `powershell -Command 'rg -e "rm file"'`,
		`rg 'Remove-Item' .`, `rg "del" helpers`, `echo delete`, `dir /s`,
		`git diff --stat`, `git clean -ndx`, `git reset --soft HEAD~1`,
		`go test ./...`, `dotnet format`, `reg query HKCU\Example`, `robocopy src dst /E`,
	} {
		if reason := windowsCommandRisk(command); reason != "" {
			t.Errorf("unexpected review for %q: %s", command, reason)
		}
	}
}

func TestWindowsCommandApprovalPolicy(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows executor policy")
	}
	e := NewExecutor(t.TempDir())
	for _, cmd := range []string{`cmd.exe /c del report.txt`, `cmd.exe //d //c del report.txt`, `powershell -Command 'Remove-Item report.txt'`} {
		var blocked *CommandBlockedError
		if err := e.enforceCommandGuard(context.Background(), cmd); !errors.As(err, &blocked) {
			t.Fatalf("unattended command: %v", err)
		}
		asked := 0
		approve := false
		ctx := ContextWithCommandApprover(context.Background(), func(_ context.Context, req CommandRequest) (bool, error) {
			asked++
			if req.Command != cmd || req.Reason != "file or directory deletion" {
				t.Fatalf("wrong approval details: %+v", req)
			}
			return approve, nil
		})
		if err := e.enforceCommandGuard(ctx, cmd); !errors.Is(err, ErrCommandDenied) || asked != 1 {
			t.Fatalf("denied command: %v, asked %d times", err, asked)
		}
		e.SetCommandApproval(false)
		if err := e.enforceCommandGuard(ctx, cmd); !errors.As(err, &blocked) || asked != 1 {
			t.Fatalf("approval disabled: %v, asked %d times", err, asked)
		}
		e.SetCommandApproval(true)
		approve = true
		if err := e.enforceCommandGuard(ctx, cmd); err != nil || asked != 2 {
			t.Fatalf("approved command: %v, asked %d times", err, asked)
		}
		if err := e.enforceCommandGuard(context.Background(), cmd); !errors.As(err, &blocked) {
			t.Fatalf("approval must not carry over: %v", err)
		}
		if err := NewCommandGuard("allowlist", []string{"cmd.exe", "powershell"}).Check(cmd); err == nil || errors.As(err, &blocked) {
			t.Fatalf("allowlist must refuse risky shell arguments outright: %v", err)
		}
		if err := NewCommandGuard("off", nil).Check(cmd); err != nil {
			t.Fatalf("guard explicitly disabled: %v", err)
		}
	}
}

func TestWindowsTerminalInputGuard(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows pipe input")
	}
	// No terminal exists: even a regression here cannot run the input.
	a := &Agent{Executor: NewExecutor(t.TempDir())}
	for _, submit := range []bool{true, false} {
		for _, background := range []bool{true, false} {
			_, err := handleTerminalSend(context.Background(), a, map[string]any{
				"session_id": "absent", "text": "Remove-Item report.txt\r\n",
				"submit": submit, "run_in_background": background,
			})
			var blocked *CommandBlockedError
			if !errors.As(err, &blocked) {
				t.Fatalf("submit=%t background=%t: %v", submit, background, err)
			}
		}
	}
}
