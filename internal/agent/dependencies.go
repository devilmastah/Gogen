package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gogen/internal/treesitter"
)

type DependencyResult struct {
	Symbol             string
	DirectDependents   []string
	IndirectDependents []string
	ImpactScore        int
	Recommendation     string
	Method             string
}

// computeImpact sets ImpactScore and Recommendation based on direct and indirect dependents.
func (r *DependencyResult) computeImpact() {
	if r == nil {
		return
	}
	r.ImpactScore = len(r.DirectDependents) + len(r.IndirectDependents)*2
	switch {
	case r.ImpactScore > 20:
		r.Recommendation = "⚠️  High impact change - consider breaking into smaller changes"
	case r.ImpactScore > 10:
		r.Recommendation = "⚡ Medium impact change"
	default:
		r.Recommendation = "✅ Low impact change"
	}
}

// DependencyAnalysis analyzes the impact of changing a symbol.
// Uses tree-sitter for supported languages, falls back to text search.
// It powers the call_graph tool's "impact" direction: dependents (all
// references, not just call sites), mentions of their paths, and a risk estimate.
func (e *Executor) DependencyAnalysis(ctx context.Context, symbol, subpath string) (string, error) {
	return e.dependencyAnalysis(ctx, symbol, subpath, "")
}

func (e *Executor) dependencyAnalysis(ctx context.Context, symbol, subpath, glob string) (string, error) {
	if symbol == "" {
		return "", fmt.Errorf("symbol is required")
	}

	searchRoot, relPrefix, err := e.searchRoot(subpath)
	if err != nil {
		return "", err
	}

	// skips collects unreadable-subtree errors from whichever walk runs so a
	// partial impact analysis is flagged rather than presented as complete.
	skips := &walkSkips{}

	result := &DependencyResult{Symbol: symbol}
	var hasAST, hasText bool
	err = e.walkSymbolReferences(ctx, searchRoot, relPrefix, glob, symbol, skips,
		func(filePath string, _ []treesitter.Reference, ast bool) error {
			hasAST = hasAST || ast
			hasText = hasText || !ast
			result.DirectDependents = append(result.DirectDependents, filePath)
			return nil
		})
	if err != nil {
		return "", err
	}
	result.Method = referenceMethod(hasAST, hasText)
	var partial bool
	result.IndirectDependents, partial, err = e.findIndirectDependents(ctx, result.DirectDependents, subpath, glob)
	if err != nil {
		return "", err
	}
	result.computeImpact()
	if partial {
		result.Recommendation = "… truncated (path mentions incomplete; narrow path/glob before estimating impact)"
	}
	return formatDependencyResult(result) + skips.footer(), nil
}

func (e *Executor) findIndirectDependents(ctx context.Context, directDependents []string, subpath, glob string) ([]string, bool, error) {
	// One alternation over every direct dependent, searched once through the
	// structured API. The previous per-dependent loop parsed SearchCode's
	// context-free output as "path:line:content", but that mode returns the
	// grouped layout (a bare path line followed by "line:content" lines), so
	// every line failed to parse and indirect dependents were never found.
	quoted := make([]string, 0, len(directDependents))
	for _, dep := range directDependents {
		if dep == "" {
			continue
		}
		quoted = append(quoted, regexp.QuoteMeta(dep))
	}
	if len(quoted) == 0 {
		return nil, false, nil
	}
	pattern := "(?:" + strings.Join(quoted, "|") + ")"
	matches, partial, err := e.searchCodeMatches(ctx, pattern, subpath, glob, false, true)
	if err != nil {
		return nil, false, err
	}

	direct := make(map[string]bool, len(directDependents))
	for _, dep := range directDependents {
		direct[dep] = true
	}
	indirect := make(map[string]bool)
	for _, m := range matches {
		if !direct[m.Path] {
			indirect[m.Path] = true
		}
	}

	// Convert to a sorted slice: map iteration order is randomized, and a
	// deterministic order keeps repeated impact analyses byte-identical
	// (prompt-cache stable across retries).
	var result []string
	for file := range indirect {
		result = append(result, file)
	}
	slices.Sort(result)

	return result, partial, nil
}

func formatDependencyResult(result *DependencyResult) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Dependency analysis for %q (method: %s):\n\n", result.Symbol, result.Method)

	fmt.Fprintf(&b, "Direct dependents: %d\n", len(result.DirectDependents))
	for _, dep := range result.DirectDependents {
		fmt.Fprintf(&b, "  - %s\n", dep)
	}

	fmt.Fprintf(&b, "\nIndirect dependents: %d (path mentions only, not resolved imports)\n", len(result.IndirectDependents))
	for _, dep := range result.IndirectDependents {
		fmt.Fprintf(&b, "  - %s\n", dep)
	}

	fmt.Fprintf(&b, "\nImpact score: %d\n", result.ImpactScore)
	fmt.Fprintf(&b, "%s\n", result.Recommendation)

	return b.String()
}
