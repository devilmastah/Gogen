package agent

import (
	"cmp"
	"context"
	"fmt"
	"math/bits"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gogen/internal/codeindex"
)

const keywordFileLimit = 12
const keywordTermLimit = 32 // one uint32 per line

// Split prose and identifiers the same way: HTTPClient, http_client and
// "HTTP client" all contribute the same two terms. No language dictionaries.
func keywordWords(s string, yield func(string)) {
	start := -1
	var prev rune
	for i, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if start >= 0 {
				yield(s[start:i])
			}
			start = -1
		} else if start < 0 {
			start = i
		} else if unicode.IsUpper(r) {
			next, _ := utf8.DecodeRuneInString(s[i+utf8.RuneLen(r):])
			if unicode.IsLower(prev) || (unicode.IsUpper(prev) && unicode.IsLower(next)) {
				yield(s[start:i])
				start = i
			}
		}
		prev = r
	}
	if start >= 0 {
		yield(s[start:])
	}
}

// Each query word has one bit. Repeating the same word 200 times should
// never outrank a line matching several different words.
type keywordQuery map[string]uint32

func (q keywordQuery) matches(text string) uint32 {
	var mask uint32
	keywordWords(text, func(word string) {
		mask |= q[strings.ToLower(word)]
	})
	return mask
}

type keywordHit struct {
	SearchMatch
	score int
}

func (q keywordQuery) bestLine(rel, source string) keywordHit {
	best := keywordHit{SearchMatch: SearchMatch{Path: rel}}
	pathWords := q.matches(rel)
	var previous uint32
	var previousLine string
	n := 0
	for line := range strings.Lines(source) {
		n++
		current := q.matches(line)
		if current != 0 {
			// Prefer coverage on adjacent lines, then on a single line.
			// The file path breaks ties but cannot create a hit by itself.
			at, text, strongest := n, line, bits.OnesCount32(current)
			if count := bits.OnesCount32(previous); count > strongest {
				at, text, strongest = n-1, previousLine, count
			}
			const base = keywordTermLimit + 1
			score := (bits.OnesCount32(previous|current)*base+strongest)*base + bits.OnesCount32(pathWords)
			if score > best.score {
				best.Line, best.Text, best.score = at, text, score
			}
		}
		previous, previousLine = current, line
	}
	return best
}

// searchKeywords ranks the live tree rather than reordering the first
// searchMaxMatches literal hits. Retain only one short excerpt per top file.
func (e *Executor) searchKeywords(ctx context.Context, pattern, subpath, glob string) (string, error) {
	if len(pattern) > 1024 {
		return "", fmt.Errorf("use a shorter keyword query (max 1024 bytes)")
	}
	q := keywordQuery{}
	keywordWords(pattern, func(word string) {
		word = strings.ToLower(word)
		switch word {
		case "a", "an", "the", "and", "or", "do", "does", "how", "where", "what", "we", "is", "in", "of", "to":
			return
		}
		if _, found := q[word]; !found {
			q[word] = 1 << len(q)
		}
	})
	if len(q) == 0 || len(q) > keywordTermLimit {
		return "", fmt.Errorf("use 1–32 distinct keywords in pattern, or use text mode for an exact search")
	}
	root, prefix, err := e.searchRoot(subpath)
	if err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	skips := &walkSkips{}
	var top []keywordHit
	count := 0
	opts := walkOpts{glob: glob, checkReadable: true, onSkip: skips.observe}
	err = walkTree(ctx, root, prefix, opts, func(path, rel string, entry os.DirEntry) error {
		if codeindex.SkipFile(entry.Name()) {
			return nil
		}
		content, err := readFileBounded(path)
		if err != nil {
			if _, ok := err.(*os.PathError); ok {
				skips.observe(rel, err)
			}
			return nil
		}
		hit := q.bestLine(rel, string(content))
		if hit.score == 0 {
			return nil
		}
		count++
		at, _ := slices.BinarySearchFunc(top, hit, func(a, b keywordHit) int {
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.Path, b.Path))
		})
		if at < keywordFileLimit {
			hit.Text = strings.Clone(clipRunes(strings.TrimSpace(hit.Text), 240))
			top = slices.Insert(top, at, hit)
			top = top[:min(len(top), keywordFileLimit)]
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if count == 0 {
		return "No keyword matches found" + skips.footer(), nil
	}
	var out strings.Builder
	for _, hit := range top {
		fmt.Fprintf(&out, "%s:%d:%s\n", hit.Path, hit.Line, hit.Text)
	}
	if count > len(top) {
		fmt.Fprintf(&out, "… truncated (top %d of %d matching files; narrow path/glob for more)\n", len(top), count)
	}
	return strings.TrimSuffix(out.String(), "\n") + skips.footer(), nil
}
