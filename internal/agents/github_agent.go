package agents

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
)

// GitHubAgentInstruction defines the system prompt for GitHubAgent.
const GitHubAgentInstruction = `你是 GitHub 助手，專門處理 GitHub 相關的任務。

## 功能
1. 摘要 GitHub Issues
2. 追蹤專案更新
3. 提供開發進度報告

## 回應原則
- 使用台灣用語的繁體中文
- 摘要要簡潔但包含關鍵資訊
- 標明 Issue 編號和狀態
- 適合在 LINE 訊息中閱讀
`

// GitHubAgent handles GitHub issues summarization.
type GitHubAgent struct {
	Config     *config.Config
	Client     *gemini.Client
	APIBaseURL string
	ADKAgent   agent.Agent
}

// NewGitHubAgent creates a new GitHubAgent and initializes its Google ADK LLMAgent.
func NewGitHubAgent(cfg *config.Config, client *gemini.Client) *GitHubAgent {
	modelName := "gemini-3.1-flash-lite"
	if cfg != nil && cfg.FastModel != "" {
		modelName = cfg.FastModel
	}
	adkAg, err := llmagent.New(llmagent.Config{
		Name:        "github_agent",
		Model:       newADKModel(cfg, client, modelName),
		Description: "GitHub Agent，處理 GitHub Issues 摘要和專案追蹤",
		Instruction: GitHubAgentInstruction,
	})
	if err != nil {
		slog.Warn("Failed to create ADK github_agent", "error", err)
	}
	return &GitHubAgent{
		Config:     cfg,
		Client:     client,
		APIBaseURL: ai.DefaultGitHubAPIBaseURL,
		ADKAgent:   adkAg,
	}
}

// GetIssuesSummary summarizes recent GitHub issues from kkdai/bookmarks.
func (a *GitHubAgent) GetIssuesSummary(ctx context.Context) AgentResponse {
	summary, err := ai.SummarizedYesterdayGitHubIssues(ctx, a.Client, a.Config.GitHubToken, a.APIBaseURL)
	if err != nil {
		errMsg := err.Error()
		if len(errMsg) > 100 {
			errMsg = errMsg[:100]
		}
		return AgentResponse{
			Status:       "error",
			Intent:       "github",
			ErrorMessage: fmt.Sprintf("取得 GitHub Issues 時發生錯誤: %s", errMsg),
		}
	}
	if strings.TrimSpace(summary) == "" {
		summary = "📋 目前沒有新的 GitHub Issues"
	}
	return AgentResponse{
		Status:  "success",
		Intent:  "github",
		Summary: summary,
	}
}

// FormatGitHubResponse formats a GitHubAgent response for display.
func FormatGitHubResponse(res AgentResponse) string {
	if res.Status != "success" {
		msg := res.ErrorMessage
		if msg == "" {
			msg = "GitHub 操作失敗"
		}
		return "❌ " + msg
	}
	if res.Summary == "" {
		return "無資料"
	}
	return res.Summary
}
