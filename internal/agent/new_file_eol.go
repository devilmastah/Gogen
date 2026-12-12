package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Only creation consults project rules. Applying them to existing files
// would turn a local edit into a formatting change. Never infer from GOOS.
func (e *Executor) newFileContent(target, content string) string {
	if !strings.Contains(content, "\n") || strings.ContainsRune(content, 0) {
		return content
	}
	root, err := evalPath(e.GetWorkingDir())
	if err != nil || !isWithinRoot(target, root) {
		return content
	}
	style := e.gitLineEnding(root, target)
	if style == "binary" {
		return content
	}
	if style == "" {
		style = editorLineEnding(root, target)
	}
	content = normalizeCRLF(content)
	if style == "crlf" {
		return strings.ReplaceAll(content, "\n", "\r\n")
	}
	return content
}

// Ask Git to resolve nested .gitattributes and macros. A global checkout
// preference (core.autocrlf) isn't an explicit per-path project convention.
func (e *Executor) gitLineEnding(root, target string) string {
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd, err := e.NewGitCmd(ctx, "check-attr", "-z", "text", "eol", "--", filepath.ToSlash(rel))
	if err != nil {
		return ""
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	// Each requested attribute is reported as path NUL name NUL value NUL.
	fields := strings.Split(string(out), "\x00")
	if len(fields) < 6 {
		return ""
	}
	if fields[2] == "unset" {
		return "binary"
	}
	if fields[5] == "lf" || fields[5] == "crlf" {
		return fields[5]
	}
	return ""
}

// Read only project-local end_of_line rules, nearest directory first and
// last matching section first within each file. Do not follow config links.
func editorLineEnding(root, target string) string {
	for dir := filepath.Dir(target); isWithinRoot(dir, root); dir = filepath.Dir(dir) {
		name := filepath.Join(dir, ".editorconfig")
		info, err := os.Lstat(name)
		if err == nil && info.Mode().IsRegular() && info.Size() <= 256*1024 {
			if data, err := os.ReadFile(name); err == nil {
				rel, _ := filepath.Rel(dir, target)
				style, stop := editorSectionEOL(string(data), filepath.ToSlash(rel))
				if style != "" || stop {
					return style
				}
			}
		}
		if dir == root || filepath.Dir(dir) == dir {
			break
		}
	}
	return ""
}

func editorSectionEOL(config, rel string) (style string, stop bool) {
	header, matched := true, false
	for line := range strings.SplitSeq(strings.TrimPrefix(config, utf8BOM), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			header = false
			matched = editorPatternMatches(line[1:len(line)-1], rel)
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.ToLower(strings.TrimSpace(value))
		if header && key == "root" {
			stop = value == "true"
		}
		if matched && key == "end_of_line" {
			switch value {
			case "lf", "crlf", "unset":
				style = value
			}
		}
	}
	return style, stop
}

// Reuse GoGen's path globs, including **, plus common *.{js,ts} sections.
func editorPatternMatches(pattern, rel string) bool {
	match := func(p string) bool {
		if strings.HasPrefix(p, "/") {
			return matchGlobPattern("."+p, "./"+rel)
		}
		return matchGlobPattern(p, rel)
	}
	left, rest, ok := strings.Cut(pattern, "{")
	if !ok {
		return match(pattern)
	}
	choices, right, ok := strings.Cut(rest, "}")
	if !ok {
		return false
	}
	for choice := range strings.SplitSeq(choices, ",") {
		if match(left + choice + right) {
			return true
		}
	}
	return false
}
