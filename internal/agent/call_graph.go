package agent

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"

	"gogen/internal/treesitter"
)

// callSiteRE matches an identifier followed by optional whitespace and an opening parenthesis.
var callSiteRE = regexp.MustCompile(`\b([a-zA-Z_]\w*)\s*\(`)

type CallGraphResult struct {
	Symbol  string
	Callers []FunctionRef
	Callees []FunctionRef
	Method  string // "AST", "text", or a mix
}

type FunctionRef struct {
	Name string
	File string
	Line int
}

// CallGraph analyzes the call graph for a symbol.
// Uses the Go parser, tree-sitter or text patterns on a per-file basis.
func (e *Executor) CallGraph(ctx context.Context, symbol, subpath, glob string, direction string) (string, error) {
	if symbol == "" {
		return "", fmt.Errorf("symbol is required")
	}
	if direction == "impact" {
		return e.dependencyAnalysis(ctx, symbol, subpath, glob)
	}

	searchRoot, relPrefix, err := e.searchRoot(subpath)
	if err != nil {
		return "", err
	}

	// skips collects unreadable-subtree errors from whichever walk runs so an
	// incomplete call graph is flagged.
	skips := &walkSkips{}

	result, err := e.collectCallGraph(ctx, searchRoot, relPrefix, glob, symbol, skips, true)
	if err != nil {
		return "", err
	}
	return formatCallGraph(result, direction) + skips.footer(), nil
}

// isDefinitionLine reports whether line is a definition of symbol: a
// function/method declaration in any supported language (Go, Python,
// JavaScript/TypeScript, Rust), including Go methods with receivers and
// generic methods, or a JS/TS function expression bound to a
// const/let/var declaration. It is the shared gate (via classifyDefinitionLine)
// that keeps the call-graph text fallback, find_symbol, and the list_definitions
// text outline in agreement about what counts as a definition.
func isDefinitionLine(line, symbol string) bool {
	kind, name, rest, ok := classifyDefinitionLine(line)
	if !ok || name != symbol {
		return false
	}
	switch kind {
	case "func":
		return true
	case "const", "var":
		// JS/TS function expression: `const M = (` / `let M =(`.
		rest = strings.TrimLeft(rest, "=")
		return strings.HasPrefix(strings.TrimSpace(rest), "(")
	}
	return false
}

func (e *Executor) collectCallGraph(ctx context.Context, searchRoot, relPrefix, glob, symbol string, skips *walkSkips, syntax bool) (*CallGraphResult, error) {
	result := &CallGraphResult{Symbol: symbol}
	needle := []byte(symbol)
	var hasAST, hasText bool
	callPattern := `\b` + regexp.QuoteMeta(symbol) + `\s*\(`
	callRe, err := compileSearchPattern(callPattern, false)
	if err != nil {
		return nil, err
	}
	err = e.walkReadableFiles(ctx, searchRoot, relPrefix, glob, skips, false,
		func(path, rel string, content []byte) error {
			if !bytes.Contains(content, needle) {
				return nil
			}
			if syntax && filepath.Ext(path) == ".go" && result.addGoCalls(rel, content) {
				hasAST = true
				return nil
			}
			// A nil line set means text fallback, an empty one means the
			// grammar found no identifiers (e.g. a comment-only match).
			var identifiers map[int]bool
			if syntax && treesitter.ReferenceSearchSupported(path) {
				if refs, err := treesitter.FindSymbolReferences(path, content, symbol); err == nil {
					identifiers = make(map[int]bool, len(refs))
					for _, ref := range refs {
						identifiers[ref.Line] = true
					}
					hasAST = true
				}
			}
			hasText = hasText || identifiers == nil
			lines := strings.Split(string(content), "\n")
			for i, line := range lines {
				if !strings.Contains(line, symbol) || (identifiers != nil && !identifiers[i+1]) {
					continue
				}
				if isDefinitionLine(line, symbol) {
					var calls []string
					if strings.Contains(line, "{") {
						calls = extractCalleesFromBody(lines, i+1, symbol)
					} else {
						calls = extractCalleesFromLine(line, symbol)
					}
					for _, name := range calls {
						result.Callees = append(result.Callees, FunctionRef{name, rel, i + 1})
					}
				} else if callRe.MatchString(line) {
					result.Callers = append(result.Callers, FunctionRef{symbol, rel, i + 1})
				}
			}
			return nil
		})
	if err != nil {
		return nil, err
	}

	result.Method = referenceMethod(hasAST, hasText)
	result.Callers = dedupeFunctionRefs(result.Callers)
	result.Callees = dedupeFunctionRefs(result.Callees)

	return result, nil
}

// addGoCalls works without CGO or a module checkout. Match syntax, not
// types: methods with the same name on different receivers are candidates.
func (r *CallGraphResult) addGoCalls(rel string, content []byte) bool {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, rel, content, parser.SkipObjectResolution)
	if err != nil {
		return false
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		inTarget := ok && fn.Name.Name == r.Symbol
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id := goCallName(call.Fun)
			if id == nil {
				return true
			}
			// Ignore //line directives: the user opens the physical file.
			ref := FunctionRef{id.Name, rel, set.PositionFor(id.Pos(), false).Line}
			if id.Name == r.Symbol {
				r.Callers = append(r.Callers, ref)
			} else if inTarget && !builtinOrKeywordNames[id.Name] {
				r.Callees = append(r.Callees, ref)
			}
			return true
		})
	}
	return true
}

func goCallName(expr ast.Expr) *ast.Ident {
	switch f := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return f
	case *ast.SelectorExpr:
		return f.Sel
	case *ast.IndexExpr:
		return goCallName(f.X)
	case *ast.IndexListExpr:
		return goCallName(f.X)
	}
	return nil
}

// extractCalleesFromBody finds function calls within the function body starting at defLine.
// It uses brace counting to find the function body, then extracts identifiers followed by `(`.
func extractCalleesFromBody(lines []string, defLine int, symbol string) []string {
	if defLine <= 0 || defLine > len(lines) {
		return nil
	}

	// Find the opening brace of the function body.
	start := defLine - 1 // 0-based
	braceDepth := 0
	bodyStart := -1
	for i := start; i < len(lines); i++ {
		for _, ch := range lines[i] {
			if ch == '{' {
				braceDepth++
				if bodyStart < 0 {
					bodyStart = i + 1 // 1-based line of opening brace
				}
			}
			if ch == '}' {
				braceDepth--
			}
		}
		if bodyStart > 0 && braceDepth == 0 {
			// Found the closing brace.
			return extractCallsFromLines(lines, bodyStart, i+1, symbol)
		}
	}
	// If we didn't find a closing brace, scan to end of file.
	if bodyStart > 0 {
		return extractCallsFromLines(lines, bodyStart, len(lines), symbol)
	}
	return nil
}

// extractCallsFromLines finds function calls (identifiers followed by `(`) in the given line range,
// excluding the symbol itself.
func extractCallsFromLines(lines []string, start, end int, symbol string) []string {
	seen := make(map[string]bool)
	var callees []string

	callRe := callSiteRE
	for i := start - 1; i < end && i < len(lines); i++ {
		line := lines[i]
		matches := callRe.FindAllStringSubmatch(line, -1)
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			name := m[1]
			// Skip the symbol itself and common keywords.
			if name == symbol || builtinOrKeywordNames[name] {
				continue
			}
			if !seen[name] {
				seen[name] = true
				callees = append(callees, name)
			}
		}
	}
	return callees
}

// extractCalleesFromLine extracts function calls from a single line (best-effort for text search).
func extractCalleesFromLine(line, symbol string) []string {
	return extractCallsFromLines([]string{line}, 1, 2, symbol)
}

// builtinOrKeywordNames is a static set of common keywords, builtins, and package
// names excluded from text-based call-graph extraction. It is only ever read.
var builtinOrKeywordNames = map[string]bool{
	// Go keywords and builtins
	"true": true, "false": true, "nil": true,
	"len": true, "cap": true, "make": true, "new": true, "append": true,
	"delete": true, "copy": true, "close": true, "panic": true, "recover": true,
	"print": true, "println": true,
	// Control flow keywords (all languages)
	"if": true, "else": true, "for": true, "while": true, "switch": true,
	"case": true, "default": true, "return": true, "range": true,
	"break": true, "continue": true, "fallthrough": true,
	// Common package names that appear as function call targets
	"fmt": true, "log": true, "os": true, "io": true, "strings": true,
	"strconv": true, "filepath": true, "path": true, "context": true,
	"time": true, "json": true, "http": true, "exec": true, "regexp": true,
	"sort": true, "math": true, "sync": true, "errors": true,
	// JS/Python keywords
	"null": true, "undefined": true, "self": true, "cls": true,
	"import": true, "from": true, "class": true, "try": true, "catch": true,
	"finally": true, "raise": true, "yield": true, "async": true, "await": true,
}

func dedupeFunctionRefs(refs []FunctionRef) []FunctionRef {
	seen := make(map[string]bool)
	var result []FunctionRef

	for _, ref := range refs {
		key := fmt.Sprintf("%s:%s:%d", ref.Name, ref.File, ref.Line)
		if !seen[key] {
			seen[key] = true
			result = append(result, ref)
		}
	}

	return result
}

func formatCallGraph(result *CallGraphResult, direction string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Call graph for %q (method: %s):\n\n", result.Symbol, result.Method)

	if direction != "callees" && len(result.Callers) > 0 {
		b.WriteString("Callers (who calls this):\n")
		for _, c := range result.Callers {
			fmt.Fprintf(&b, "  at %s:%d\n", c.File, c.Line)
		}
		b.WriteString("\n")
	}

	if direction != "callers" && len(result.Callees) > 0 {
		b.WriteString("Callees (what this calls):\n")
		for _, c := range result.Callees {
			fmt.Fprintf(&b, "  %s() at %s:%d\n", c.Name, c.File, c.Line)
		}
	}

	if direction != "callees" && len(result.Callers) == 0 {
		b.WriteString("Callers: none found\n\n")
	}
	if direction != "callers" && len(result.Callees) == 0 {
		b.WriteString("Callees: none found (or could not be determined)\n")
	}

	return b.String()
}
