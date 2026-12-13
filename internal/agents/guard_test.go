package agents

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/firestore"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"github.com/kkdai/linebot-helper-go/internal/loader"
	"github.com/kkdai/linebot-helper-go/internal/services"
)

func isRedactUserIDCall(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == "redact" && sel.Sel.Name == "UserID"
}

func TestNoRawUserIDInAgentsLogsGuard(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/agents dir: %v", err)
	}

	fset := token.NewFileSet()
	var violations []string

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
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
			pkgIdent, ok := sel.X.(*ast.Ident)
			if !ok || pkgIdent.Name != "slog" {
				return true
			}

			for i := 0; i+1 < len(call.Args); i++ {
				lit, ok := call.Args[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				key, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				lower := strings.ToLower(key)
				if lower == "user_id" || lower == "userid" {
					valExpr := call.Args[i+1]
					if !isRedactUserIDCall(valExpr) {
						pos := fset.Position(valExpr.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: slog key %q must wrap value with redact.UserID(...)",
							e.Name(), pos.Line, key,
						))
					}
				}
			}
			return true
		})
	}

	for _, v := range violations {
		t.Error(v)
	}
}

func TestOrchestrator_NoRawUserIDInLogs(t *testing.T) {
	const rawUserID = "U-agents-raw-secret-123456789"

	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	cfg := &config.Config{
		ChatModel: "gemini-3.1-flash-lite",
		FastModel: "gemini-3.1-flash-lite",
	}
	gClient := gemini.NewClient("proj", "global", "fake-key")
	sm := services.NewSessionManager(30, 20, 300, firestore.NewMemoryKVStore(true))
	orch := NewOrchestrator(cfg, gClient, sm, loader.NewLoader("", ""))

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately so no network call is attempted; DetectIntents + slog still run
	_ = orch.ProcessText(ctx, rawUserID, "你好", "normal")

	logs := logBuf.String()
	if strings.Contains(logs, rawUserID) {
		t.Fatalf("agents logs leaked raw user ID %q!\nlogs:\n%s", rawUserID, logs)
	}
	if !strings.Contains(logs, "Detected intents") {
		t.Fatalf("expected Detected intents log line, got:\n%s", logs)
	}
}
