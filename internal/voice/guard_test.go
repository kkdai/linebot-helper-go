package voice

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const singleWriterGuidance = "all WebSocket writes must go through the single-writer goroutine in internal/voice/ws_writer.go"

var bannedWSWriteMethods = map[string]bool{
	"WriteMessage": true,
	"WriteJSON":    true,
	"WriteControl": true,
	"NextWriter":   true,
}

func findDirectWSWrites(files []string, allowedBasename string) []string {
	var violations []string
	fset := token.NewFileSet()

	for _, fullPath := range files {
		base := filepath.Base(fullPath)
		if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") || base == allowedBasename {
			continue
		}

		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: parse error: %v", fullPath, err))
			continue
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if bannedWSWriteMethods[sel.Sel.Name] {
				pos := fset.Position(call.Pos())
				violations = append(violations, fmt.Sprintf(
					"%s:%d: direct %s call is forbidden; %s",
					base, pos.Line, sel.Sel.Name, singleWriterGuidance,
				))
			}
			return true
		})
	}

	return violations
}

func TestSingleWriterGuard(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/voice dir: %v", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, e.Name())
		}
	}
	files = append(files, filepath.Join("..", "handlers", "voice_ws.go"))

	violations := findDirectWSWrites(files, "ws_writer.go")
	for _, v := range violations {
		t.Error(v)
	}
}
