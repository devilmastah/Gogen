package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gogen/internal/treesitter"
)

// SymbolRef represents a reference to a symbol found in a file.
type SymbolRef struct {
	File    string // Relative file path
	Line    int    // Line number (1-based)
	Content string // Line content
}

// ErrNoResults is returned by ASTFallback.Run() when both AST and text search
// fail to produce results.
var ErrNoResults = errors.New("no results found in AST or text search")

// ASTFallback is a generic helper that tries AST-based search first,
// then falls back to text-based search if AST returns no results.
// Use only for whole-query fallback, not for mixed-language references.
type ASTFallback[T any] struct {
	ASTFunc   func() (T, error) // AST-based search function
	TextFunc  func() (T, error) // Text-based fallback function
	HasResult func(T) bool      // Check if result has content
}

// Run executes AST search first, then falls back to text search if needed.
func (a *ASTFallback[T]) Run() (T, error) {
	result, err := a.ASTFunc()
	if err == nil && a.HasResult(result) {
		return result, nil
	}
	// AST failed or returned no results, try text fallback
	textResult, textErr := a.TextFunc()
	if textErr != nil {
		// Both paths failed. Return the more informative error.
		if err != nil {
			return result, err
		}
		return result, fmt.Errorf("%w: %v", ErrNoResults, textErr)
	}
	return textResult, nil
}

// walkReadableFiles walks searchRoot (optionally filtered by glob) and hands
// every readable file's path, workspace-relative path, and content to fn. A
// file that cannot be read is skipped rather than aborting the walk, so one
// unreadable file cannot hide every match (skips records them for the result
// footer). parsedOnly restricts the walk to files tree-sitter can parse — the
// AST passes — while the text passes scan every file.
//
// It owns the walk options and the read/skip policy every symbol search shares
// (find_symbol, call_graph, rename, call_graph impact, dependencies); the
// callers differ only in what they do with the content. Deliberately does NOT
// check treesitter.Enabled(): each caller decides when the AST pass applies.
func (e *Executor) walkReadableFiles(ctx context.Context, searchRoot, relPrefix, glob string, skips *walkSkips,
	parsedOnly bool, fn func(path, rel string, content []byte) error) error {

	return walkTree(ctx, searchRoot, relPrefix, walkOpts{glob: glob, checkReadable: true, onSkip: skips.observe}, func(path, rel string, _ os.DirEntry) error {
		if parsedOnly && !treesitter.ReferenceSearchSupported(path) {
			return nil
		}
		// Bounded read: the walker only hands over regular files, and the
		// read itself re-checks the size cap so a file that grew after the
		// stat cannot be loaded whole.
		content, err := readFileBounded(path)
		if err != nil {
			return nil
		}
		return fn(path, rel, content)
	})
}

// walkSymbolReferences is for read-only navigation, not rename. Decide how
// to search each file independently so a hit in one language cannot hide
// references in another. Don't turn a successful parse with zero hits into
// unrestricted text search: it would reintroduce comments and literals.
func (e *Executor) walkSymbolReferences(ctx context.Context, searchRoot, relPrefix, glob, symbol string, skips *walkSkips,
	visitor func(rel string, refs []treesitter.Reference, ast bool) error) error {
	needle := []byte(symbol)
	word, err := regexp.Compile(`\b` + regexp.QuoteMeta(symbol) + `\b`)
	if err != nil {
		return err
	}
	return e.walkReadableFiles(ctx, searchRoot, relPrefix, glob, skips, false, func(path, rel string, content []byte) error {
		if !bytes.Contains(content, needle) {
			return nil
		}
		if treesitter.ReferenceSearchSupported(path) {
			if refs, err := treesitter.FindSymbolReferences(path, content, symbol); err == nil {
				// Java's identifier query omits type_identifier. It also drives
				// rename, so only supplement it here, in read-only navigation.
				if strings.EqualFold(filepath.Ext(path), ".java") && bytes.Count(content, needle) > len(refs) {
					if tokens := supplementJavaReferences(content, needle, refs); len(tokens) > len(refs) {
						return visitor(rel, tokens, false)
					}
				}
				if len(refs) > 0 {
					return visitor(rel, refs, true)
				}
				return nil
			}
		}
		var refs []treesitter.Reference
		n := 0
		for line := range bytes.Lines(content) {
			n++
			if bytes.Contains(line, needle) && word.Match(line) {
				refs = append(refs, treesitter.Reference{Line: n, Text: string(bytes.TrimSpace(line))})
				if len(refs) == searchMaxMatches {
					break
				}
			}
		}
		if len(refs) == 0 {
			return nil
		}
		return visitor(rel, refs, false)
	})
}

// Consume comments, text blocks and quoted literals before identifier runs.
// Only the last alternative captures a possible identifier.
var javaToken = regexp.MustCompile(`(?s)//[^\r\n]*|/\*.*?(?:\*/|\z)|` +
	`"""(?:\\.|[^\\])*?"""|"(?:\\.|[^"\\\r\n])*"|'(?:\\.|[^'\\\r\n])*'|` +
	`([\pL\p{Nl}\p{Sc}\p{Pc}\p{Mn}\p{Mc}\p{Nd}\p{Cf}]+)`)

// Keep every AST span, adding only missing tokens. The caller labels a
// supplemented file as text because not every hit is syntax-confirmed.
func supplementJavaReferences(content, needle []byte, refs []treesitter.Reference) []treesitter.Reference {
	ast := refs
	line, lineStart := 1, 0
	for pos := 0; pos < len(content) && len(refs) < searchMaxMatches; {
		loc := javaToken.FindSubmatchIndex(content[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		pos += loc[1]
		if loc[2] < 0 || !bytes.Equal(content[start:pos], needle) {
			continue
		}
		for len(ast) > 0 && ast[0].Start < start {
			ast = ast[1:]
		}
		if len(ast) > 0 && ast[0].Start == start {
			continue
		}
		line += bytes.Count(content[lineStart:start], []byte{'\n'})
		lineStart += bytes.LastIndexByte(content[lineStart:start], '\n') + 1
		text, _, _ := bytes.Cut(content[lineStart:], []byte{'\n'})
		refs = append(refs, treesitter.Reference{Line: line, Start: start, End: pos, Text: string(bytes.TrimSpace(text))})
	}
	slices.SortFunc(refs, func(a, b treesitter.Reference) int { return a.Start - b.Start })
	return refs
}

func referenceMethod(ast, text bool) string {
	if ast && text {
		return "AST + text"
	}
	if ast {
		return "AST"
	}
	return "text"
}
