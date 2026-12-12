package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"gogen/internal/contextmgr"
)

const (
	exploreMaxEntries      = 500
	readFilesMaxCount      = 20
	readFilesMaxTotalBytes = 512 * 1024
	// readFilesParallelism bounds concurrent file reads inside one
	// read_files call. Reads are independent local I/O; a small worker pool
	// captures the win on slow filesystems without spawning unbounded
	// goroutines.
	readFilesParallelism = 4
)

// cachedGitPath caches the result of exec.LookPath("git") so repeated calls
// don't re-scan PATH.
var cachedGitPath struct {
	sync.Once
	path string
	ok   bool
}

func gitPath() (string, bool) {
	cachedGitPath.Do(func() {
		p, err := exec.LookPath("git")
		cachedGitPath.path = p
		cachedGitPath.ok = err == nil
	})
	return cachedGitPath.path, cachedGitPath.ok
}

// trackedFilesCacheEntry caches the output of `git ls-files` for a directory.
type trackedFilesCacheEntry struct {
	paths map[string]struct{}
	time  time.Time
}

var (
	trackedFilesCache   = make(map[string]trackedFilesCacheEntry)
	trackedFilesCacheMu sync.RWMutex
)

func invalidateTrackedCache(workingDir string) {
	trackedFilesCacheMu.Lock()
	delete(trackedFilesCache, workingDir)
	trackedFilesCacheMu.Unlock()
}

// trackedFilesCacheTTL is how long we cache git ls-files output before refreshing.
const trackedFilesCacheTTL = 2 * time.Second

// ListFiles lists directory entries as workspace-relative paths (same convention as
// GlobFiles / search_code), so results can be passed straight to read_file.
// When recursive is true, walks the tree (max 500 paths).
// When trackedOnly is true, results are filtered to git-tracked files.
// ctx is threaded into the tree walk so cancellation aborts large listings.
func (e *Executor) ListFiles(ctx context.Context, path string, recursive, trackedOnly bool) (string, error) {
	searchRoot, relPrefix, err := e.searchRoot(path)
	if err != nil {
		return "", err
	}
	if !recursive {
		entries, err := os.ReadDir(searchRoot)
		if err != nil {
			return "", err
		}
		var lines []string
		for _, entry := range entries {
			display := workspaceRelPath(relPrefix, entry.Name(), entry.IsDir())
			lines = append(lines, display)
		}
		if len(lines) == 0 {
			return "(empty)", nil
		}
		return strings.Join(lines, "\n"), nil
	}

	var lines []string
	skips := &walkSkips{}
	err = walkTree(ctx, searchRoot, relPrefix, walkOpts{includeDirs: true, onSkip: skips.observe}, func(path, rel string, d os.DirEntry) error {
		if d.IsDir() {
			rel += "/"
		}
		lines = append(lines, rel)
		if len(lines) >= exploreMaxEntries {
			return errExploreTruncated
		}
		return nil
	})
	if err != nil && err != errExploreTruncated {
		return "", err
	}
	slices.Sort(lines)
	if trackedOnly {
		lines = filterTracked(e.GetWorkingDir(), lines)
	}
	out := strings.Join(lines, "\n")
	if err == errExploreTruncated {
		out += fmt.Sprintf("\n… truncated (showing first %d entries)", len(lines))
	}
	if out == "" {
		out = "(empty)"
	}
	return out + skips.footer(), nil
}

// workspaceRelPath joins a workspace-relative prefix with a path segment.
// Directories keep a trailing slash for list_files output.
func workspaceRelPath(relPrefix, name string, isDir bool) string {
	display := name
	if relPrefix != "" {
		display = filepath.ToSlash(filepath.Join(relPrefix, name))
	}
	if isDir {
		display += "/"
	}
	return display
}

func filterTracked(workingDir string, paths []string) []string {
	git, ok := gitPath()
	if !ok || len(paths) == 0 {
		return paths
	}

	// Check TTL cache first.
	trackedFilesCacheMu.RLock()
	if ce, ok := trackedFilesCache[workingDir]; ok && time.Since(ce.time) < trackedFilesCacheTTL {
		tracked := ce.paths
		trackedFilesCacheMu.RUnlock()
		return filterByTrackedSet(paths, tracked)
	}
	trackedFilesCacheMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), gitLsFilesTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, "ls-files", "--cached", "--others", "--exclude-standard")
	cmd.Dir = workingDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return paths
	}
	tracked := make(map[string]struct{}, len(paths))
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			tracked[filepath.ToSlash(line)] = struct{}{}
		}
	}

	// Store in cache.
	trackedFilesCacheMu.Lock()
	trackedFilesCache[workingDir] = trackedFilesCacheEntry{paths: tracked, time: time.Now()}
	trackedFilesCacheMu.Unlock()

	return filterByTrackedSet(paths, tracked)
}

// filterByTrackedSet filters paths to only those present in the tracked set.
func filterByTrackedSet(paths []string, tracked map[string]struct{}) []string {
	if len(tracked) == 0 || len(paths) == 0 {
		// No tracked files known — return empty instead of the original
		// list so that trackedOnly=true does not silently show untracked
		// files. Callers that fall back when git is unavailable already
		// returned the unfiltered list before reaching this function.
		return nil
	}
	filtered := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := tracked[filepath.ToSlash(p)]; ok {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

var errExploreTruncated = fmt.Errorf("explore truncated")

// GlobFiles finds files matching a glob pattern under path (default .).
// Patterns may match basenames (*.go) or relative paths (internal/*.go, **/*.md).
// ctx is threaded into the tree walk so cancellation aborts large globs.
func (e *Executor) GlobFiles(ctx context.Context, pattern, subpath string, trackedOnly bool) (string, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return "", fmt.Errorf("pattern is required")
	}
	searchRoot, relPrefix, err := e.searchRoot(subpath)
	if err != nil {
		return "", err
	}

	var matches []string
	skips := &walkSkips{}
	err = walkTree(ctx, searchRoot, relPrefix, walkOpts{glob: pattern, includeHidden: true, onSkip: skips.observe}, func(path, rel string, d os.DirEntry) error {
		matches = append(matches, rel)
		if len(matches) >= exploreMaxEntries {
			return errExploreTruncated
		}
		return nil
	})
	if err != nil && err != errExploreTruncated {
		return "", err
	}
	if len(matches) == 0 {
		return "No matches found" + skips.footer(), nil
	}
	slices.Sort(matches)
	if trackedOnly {
		matches = filterTracked(e.GetWorkingDir(), matches)
	}
	out := strings.Join(matches, "\n")
	if err == errExploreTruncated {
		out += fmt.Sprintf("\n… truncated (showing first %d matches)", len(matches))
	}
	return out + skips.footer(), nil
}

func matchGlobPattern(pattern, relPath string) bool {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	relPath = filepath.ToSlash(relPath)
	if pattern == "" {
		return false
	}
	// A lone "**" is globstar for "everything": the regex translation below
	// would render it as ^(?:.*/)?$ (the leading-** branch wins over the
	// trailing-** branch for a single segment), which matches only empty or
	// directory-trailing paths — never files.
	if pattern == "**" {
		return true
	}
	// Handle ** (zero or more directories) by converting to a regex.
	if !strings.Contains(pattern, "/") {
		base := relPath
		if idx := strings.LastIndex(relPath, "/"); idx >= 0 {
			base = relPath[idx+1:]
		}
		// Simple globs (no character classes) are equivalent to the regex
		// translation and get a cached compiled regex instead of
		// re-translating via filepath.Match on every call.
		if !strings.ContainsRune(pattern, '[') {
			return matchGlobCached(pattern, base)
		}
		ok, err := filepath.Match(pattern, base)
		if err != nil {
			// Malformed pattern (filepath.ErrBadPattern). The path-based
			// branch below also treats bad patterns as no-match, so do the
			// same here rather than silently redefining a bad glob as a
			// substring match.
			return false
		}
		return ok
	}
	if strings.Contains(pattern, "**") {
		return matchGlobCached(pattern, relPath)
	}
	// Path-based patterns without ** use filepath.Match, unless they are
	// simple globs (no character classes), which use the cached regex.
	if !strings.ContainsRune(pattern, '[') {
		return matchGlobCached(pattern, relPath)
	}
	ok, err := filepath.Match(pattern, relPath)
	if err != nil {
		return false
	}
	return ok
}

// matchGlobCached matches a glob pattern (no character classes) against path
// using a compiled regex that is memoized by pattern string, so repeated
// matches with the same pattern skip re-translation. ** is supported via
// globToRegexString; the translation is equivalent to filepath.Match for the
// non-** patterns that reach this function.
func matchGlobCached(pattern, path string) bool {
	re, err := compiledRegex(globToRegexString(pattern))
	if err != nil {
		// Unreachable: globToRegexString always produces a valid regex.
		return false
	}
	return re.MatchString(path)
}

// globToRegexString converts a glob pattern into an anchored regex string.
// ** matches zero or more path segments (or everything when trailing); *
// and ? match within a single path segment. Character classes ([...]) are
// not supported; callers should fall back to filepath.Match for those.
func globToRegexString(pattern string) string {
	// Split pattern into segments, then convert each segment.
	segments := strings.Split(pattern, "/")
	var reParts []string
	reParts = append(reParts, "^")
	for i, seg := range segments {
		if i > 0 {
			reParts = append(reParts, "/")
		}
		if seg == "**" {
			// A trailing "**" (the last segment of a multi-segment pattern,
			// e.g. "src/**") matches zero or more of any character including
			// "/" (`.*`). Any other position — leading, middle, or the lone
			// "**" pattern (hence the i != 0 guard) — matches zero or more
			// path segments (`(?:.*/)?`).
			if i == len(segments)-1 && i != 0 {
				reParts = append(reParts, `.*`)
			} else {
				reParts = append(reParts, `(?:.*/)?`)
			}
		} else {
			// Convert * and ? within a single path segment (not crossing /).
			escaped := regexp.QuoteMeta(seg)
			escaped = strings.ReplaceAll(escaped, `\*`, `[^/]*`)
			escaped = strings.ReplaceAll(escaped, `\?`, `[^/]`)
			reParts = append(reParts, escaped)
		}
	}
	reParts = append(reParts, "$")
	return strings.Join(reParts, "")
}

// ReadFiles reads multiple files and returns them with path headers.
func (e *Executor) ReadFiles(paths []string) (string, error) {
	if len(paths) == 0 {
		return "", fmt.Errorf("paths is required")
	}
	if len(paths) > readFilesMaxCount {
		return "", fmt.Errorf("too many paths (max %d)", readFilesMaxCount)
	}

	type fileResult struct {
		content string
		err     error
	}
	results := make([]fileResult, len(paths))

	// Read files concurrently (bounded worker pool). Results are stored per
	// input index, so the output order, separators, and truncation below are
	// byte-identical to the sequential implementation — deterministic tool
	// results keep the conversation prompt-cache prefix stable.
	sem := make(chan struct{}, readFilesParallelism)
	var wg sync.WaitGroup
	for i, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue // empty paths are skipped, matching the sequential path
		}
		wg.Add(1)
		go func(idx int, p string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx].content, results[idx].err = e.readFileContent(p)
		}(i, path)
	}
	wg.Wait()

	var b strings.Builder
	total := 0
	truncated := false

	for i, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if results[i].err != nil {
			return "", results[i].err
		}
		content := results[i].content
		header := fmt.Sprintf("=== %s ===\n", filepath.ToSlash(path))
		block := header + string(content)
		if i > 0 {
			block = "\n" + block
		}
		if total+len(block) > readFilesMaxTotalBytes {
			truncated = true
			remain := readFilesMaxTotalBytes - total
			if remain <= len(header)+20 {
				break
			}
			// Rune-safe cut: slicing at remain could split a multi-byte
			// UTF-8 character mid-sequence and inject invalid bytes into the
			// conversation (JSON-encoding would replace them with U+FFFD).
			// Back off to a rune boundary like every other truncation path
			// (contextmgr.TruncateRuneSafe); the reported byte total uses
			// the actually-kept length, which can be a few bytes smaller.
			cut := contextmgr.TruncateRuneSafe(block, remain)
			block = cut + fmt.Sprintf("\n… truncated (%d bytes total across files)", total+len(cut))
			b.WriteString(block)
			total += len(cut)
			break
		}
		b.WriteString(block)
		total += len(block)
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("no readable files in paths")
	}
	out := b.String()
	if truncated && !strings.Contains(out, "truncated") {
		out += fmt.Sprintf("\n… truncated (read %d bytes)", total)
	}
	return out, nil
}

// readFileContent gives batched reads the same text view as read_file.
func (e *Executor) readFileContent(path string) (string, error) {
	secure, err := e.SecurePath(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(secure)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if info.Size() > searchMaxFileBytes {
		return "", fmt.Errorf("%s exceeds max file size (%d bytes)", path, searchMaxFileBytes)
	}
	content, err := os.ReadFile(secure)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return normalizeCRLF(strings.TrimPrefix(string(content), utf8BOM)), nil
}
