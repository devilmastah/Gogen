package agent

import "regexp"

// These checks cover common command lines, not the effects of arbitrary
// scripts. Match command positions (including CMD /c and PowerShell -Command)
// so reading help, searching source and passing ordinary arguments stay quiet.
const winCommandStart = `(?i)(?:^|[\r\n;&|({]|[ \t](?:call|do|else)\b)[ \t@'"]*(?:Microsoft\.PowerShell\.Management\\|[a-z]:[\\/][^'"\r\n;&|]*[\\/])?`
const winCommandEnd = `(?:\.exe)?['"]?(?:[\s/;&|)}]|$)`

// Strip launcher options only at a command boundary. A -c or -e in an
// ordinary search command is not a shell switch.
const winPSLauncher = `(?:powershell|pwsh)(?:\.exe)?["']?[ \t]+(?:-(?:(?:executionpolicy|ep|windowstyle|version|inputformat|outputformat)[ \t]+\S+|noprofile|nop|nologo|nol|noninteractive|noni|noexit|sta|mta)[ \t]+)*`

var (
	// The guard sees Git Bash's doubled slashes before MSYS converts them.
	winShellPrefix = regexp.MustCompile(winCommandStart + `(?:cmd(?:\.exe)?["']?[ \t]+(?://?[a-z:]+[ \t]+)*//?[ck][ \t]*|` + winPSLauncher + `(?:-c(?:ommand)?[ \t]+)?)`)
	winPSEncoded   = regexp.MustCompile(winCommandStart + winPSLauncher + `-(?:e|ec|enc|encodedcommand)\b`)
)

var windowsRiskRules = []struct {
	reason string
	match  *regexp.Regexp
}{
	// rm is also a PowerShell alias for Remove-Item. Check it consistently
	// even when the terminal's current shell is not known.
	{"file or directory deletion", regexp.MustCompile(winCommandStart + `(?:del|erase|rd|rmdir|rm|ri|remove-item|remove-itemproperty)` + winCommandEnd)},
	{"file or property contents cleared", regexp.MustCompile(winCommandStart + `(?:clear-content|clc|clear-item|clear-itemproperty)` + winCommandEnd)},
	{"file or directory deletion", regexp.MustCompile(`(?i)\bif\s+(?:not\s+)?exist\s+(?:"[^"]+"|\S+)\s+@?(?:del|erase|rd|rmdir)\b`)},
	{"file or directory deletion", regexp.MustCompile(`(?i)\[(?:system\.)?io\.(?:file|directory)\]::delete\s*\(`)},
	{"disk or partition changes", regexp.MustCompile(winCommandStart + `(?:diskpart|format-volume|clear-disk|initialize-disk|remove-partition|remove-virtualdisk)` + winCommandEnd)},
	{"drive formatting", regexp.MustCompile(winCommandStart + `format(?:\.com)?\s+(?:/[^\s]+\s+)*["']?[a-z]:`)},
	{"registry deletion", regexp.MustCompile(winCommandStart + `reg(?:\.exe)?["']?\s+delete\b`)},
	{"mirror, purge or move may delete files", regexp.MustCompile(winCommandStart + `robocopy(?:\.exe)?["']?[^\r\n;&|]*\s/(?:mir|purge|mov|move)\b`)},
	{"discard Git working tree changes", regexp.MustCompile(winCommandStart + `git(?:\.exe)?["']?\s+(?:-C\s+(?:"[^"]+"|'[^']+'|\S+)\s+)?(?:reset\s+[^\r\n;&|]*--hard\b|clean\s+(?:-\S+\s+)*(?:--force\b|-[a-z]*f[a-z]*\b)|(?:checkout|restore)\s+(?:--\s+)?\.['"]?(?:[\s;&|)]|$))`)},
}

func windowsCommandRisk(command string) string {
	// Inspect common nested invocations without changing what gets approved
	// or executed. Bound the number of passes for very long inputs.
	for depth := 0; depth < 4; depth++ {
		if winPSEncoded.MatchString(command) {
			return "encoded PowerShell command cannot be reviewed"
		}
		if !winShellPrefix.MatchString(command) {
			break
		}
		command = winShellPrefix.ReplaceAllString(command, ";")
	}
	for _, rule := range windowsRiskRules {
		if rule.match.MatchString(command) {
			return rule.reason
		}
	}
	return ""
}
