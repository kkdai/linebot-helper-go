package loader

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const ssrfGuardGuidance = "use NewSafeHTTPClient(timeout) from ssrf.go, or add `// ssrf:allow <reason>` if this client never contacts a user-supplied URL"

var bannedHTTPFuncs = map[string]bool{
	"Get":      true,
	"Post":     true,
	"Head":     true,
	"PostForm": true,
}

type allowDirective struct {
	hasDirective bool
	reason       string
}

// findBareHTTPClients scans non-test .go files in dir (excluding ssrf.go) and
// reports any bare http.Client composite literal, http.DefaultClient reference,
// or http.Get/Post/Head/PostForm call lacking a `// ssrf:allow <reason>` comment.
func findBareHTTPClients(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{fmt.Sprintf("read dir %s: %v", dir, err)}
	}

	var violations []string
	fset := token.NewFileSet()

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "ssrf.go" {
			continue
		}

		fullPath := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: parse error: %v", name, err))
			continue
		}

		httpAliases := findNetHTTPAliases(file)
		if len(httpAliases) == 0 {
			continue
		}

		allowsByLine := collectAllowDirectives(fset, file)

		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				return false
			}

			var offendingPos token.Pos
			var desc string

			switch node := n.(type) {
			case *ast.CompositeLit:
				if sel, ok := node.Type.(*ast.SelectorExpr); ok {
					if ident, ok := sel.X.(*ast.Ident); ok && httpAliases[ident.Name] && sel.Sel.Name == "Client" {
						offendingPos = node.Pos()
						desc = "&http.Client{...}"
					}
				}
			case *ast.SelectorExpr:
				if ident, ok := node.X.(*ast.Ident); ok && httpAliases[ident.Name] && node.Sel.Name == "DefaultClient" {
					offendingPos = node.Pos()
					desc = "http.DefaultClient"
				}
			case *ast.CallExpr:
				if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
					if ident, ok := sel.X.(*ast.Ident); ok && httpAliases[ident.Name] && bannedHTTPFuncs[sel.Sel.Name] {
						offendingPos = node.Pos()
						desc = "http." + sel.Sel.Name
					}
				}
			}

			if !offendingPos.IsValid() {
				return true
			}

			pos := fset.Position(offendingPos)
			if d, ok := lookupAllow(allowsByLine, pos.Line); ok {
				if d.reason != "" {
					return true
				}
				violations = append(violations, fmt.Sprintf(
					"%s:%d: %s has `// ssrf:allow` without a reason; %s",
					name, pos.Line, desc, ssrfGuardGuidance,
				))
				return true
			}

			violations = append(violations, fmt.Sprintf(
				"%s:%d: %s is forbidden; %s",
				name, pos.Line, desc, ssrfGuardGuidance,
			))
			return true
		})
	}

	return violations
}

func findNetHTTPAliases(file *ast.File) map[string]bool {
	aliases := make(map[string]bool)
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != "net/http" {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name != "_" && imp.Name.Name != "." {
				aliases[imp.Name.Name] = true
			}
		} else {
			aliases["http"] = true
		}
	}
	return aliases
}

func collectAllowDirectives(fset *token.FileSet, file *ast.File) map[int]allowDirective {
	directives := make(map[int]allowDirective)
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if !strings.HasPrefix(c.Text, "//") {
				continue
			}
			body := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
			if body == "ssrf:allow" {
				line := fset.Position(c.Pos()).Line
				directives[line] = allowDirective{hasDirective: true, reason: ""}
			} else if strings.HasPrefix(body, "ssrf:allow ") || strings.HasPrefix(body, "ssrf:allow\t") {
				line := fset.Position(c.Pos()).Line
				reason := strings.TrimSpace(strings.TrimPrefix(body, "ssrf:allow"))
				directives[line] = allowDirective{hasDirective: true, reason: reason}
			}
		}
	}
	return directives
}

func lookupAllow(allows map[int]allowDirective, line int) (allowDirective, bool) {
	if d, ok := allows[line]; ok && d.hasDirective {
		return d, true
	}
	if d, ok := allows[line-1]; ok && d.hasDirective {
		return d, true
	}
	return allowDirective{}, false
}

func TestNoBareHTTPClientsInLoader(t *testing.T) {
	violations := findBareHTTPClients(".")
	for _, v := range violations {
		t.Error(v)
	}
}

func TestFindBareHTTPClientsFixture(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("testdata", "guard", "sample.go.txt"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "sample.go"), src, 0o600); err != nil {
		t.Fatalf("write temp fixture: %v", err)
	}
	// ssrf.go inside the same dir must be ignored.
	if err := os.WriteFile(filepath.Join(tmpDir, "ssrf.go"), []byte("package fixture\nimport \"net/http\"\nvar _ = &http.Client{}\n"), 0o600); err != nil {
		t.Fatalf("write ssrf.go fixture: %v", err)
	}

	violations := findBareHTTPClients(tmpDir)
	if len(violations) != 7 {
		t.Fatalf("expected 7 violations, got %d:\n%s", len(violations), strings.Join(violations, "\n"))
	}

	expectedSubstrings := []string{
		"sample.go:9:",
		"sample.go:10:",
		"sample.go:11:",
		"sample.go:12:",
		"sample.go:13:",
		"sample.go:14:",
		"sample.go:17:",
	}
	for i, want := range expectedSubstrings {
		if !strings.Contains(violations[i], want) {
			t.Errorf("violation[%d] = %q, want substring %q", i, violations[i], want)
		}
		if !strings.Contains(violations[i], ssrfGuardGuidance) {
			t.Errorf("violation[%d] = %q, missing guidance %q", i, violations[i], ssrfGuardGuidance)
		}
	}
}
