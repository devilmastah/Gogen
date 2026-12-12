package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"gogen/internal/treesitter"
)

// errReferenceLimit stops the AST reference walk once searchMaxMatches
// matches have been collected. Typed sentinel so FindReferences can
// distinguish truncation from a real walk failure with errors.Is instead of
// comparing error text.
var errReferenceLimit = errors.New("reference search: result limit reached")

// FindReferences locates usages of a symbol via tree-sitter when available, otherwise word-boundary search.
// The AST walk stops after searchMaxMatches matches; when it does, the result carries the standard
// truncation footer so a partial list is never presented as complete — narrow with subpath/glob for more.
func (e *Executor) FindReferences(ctx context.Context, symbol, subpath, glob string) (string, error) {
	symbol = strings.TrimSpace(symbol)
	if symbol == "" {
		return "", fmt.Errorf("symbol is required")
	}

	searchRoot, relPrefix, err := e.searchRoot(subpath)
	if err != nil {
		return "", err
	}

	skips := &walkSkips{}
	if !treesitter.Enabled() || len(treesitter.BundledLanguages()) == 0 {
		pattern := `\b` + regexp.QuoteMeta(symbol) + `\b`
		textOut, err := e.SearchCode(ctx, pattern, subpath, glob, 0, false)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(textOut, "No matches found") {
			return fmt.Sprintf("No references found for %q", symbol), nil
		}
		return "References for " + symbol + " (text search):\n" + textOut, nil
	}

	var matches []string
	var astFiles, textFiles, outputBytes int
	err = e.walkSymbolReferences(ctx, searchRoot, relPrefix, glob, symbol, skips,
		func(rel string, refs []treesitter.Reference, ast bool) error {
			if ast {
				astFiles++
			} else {
				textFiles++
			}
			refs = refs[:min(len(refs), searchMaxMatches-len(matches))]
			for _, ref := range refs {
				line := fmt.Sprintf("%s:%d:%s", rel, ref.Line, ref.Text)
				if !ast {
					line = "[text] " + line
				}
				outputBytes += len(line) + 1
				if outputBytes > searchMaxOutputBytes {
					return errReferenceLimit
				}
				matches = append(matches, line)
			}
			if len(matches) == searchMaxMatches {
				return errReferenceLimit
			}
			return nil
		})
	if err != nil && !errors.Is(err, errReferenceLimit) {
		return "", err
	}
	if len(matches) == 0 && err == nil {
		return fmt.Sprintf("No references found for %q", symbol) + skips.footer(), nil
	}
	var b strings.Builder
	method := referenceMethod(astFiles > 0, textFiles > 0)
	fmt.Fprintf(&b, "References for %q (%d via %s in %d files):\n", symbol, len(matches), method, astFiles+textFiles)
	b.WriteString(strings.Join(matches, "\n"))
	if errors.Is(err, errReferenceLimit) {
		fmt.Fprintf(&b, "\n… truncated (showing first %d matches; narrow with subpath/glob for more)", len(matches))
	}
	return b.String() + skips.footer(), nil
}
