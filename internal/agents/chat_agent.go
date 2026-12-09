package agents

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"github.com/kkdai/linebot-helper-go/internal/services"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
)

// ChatAgentInstruction defines the system prompt for ChatAgent.
const ChatAgentInstruction = `你是一個智能助手，專門回答用戶的問題。

## 回應原則
1. 使用台灣用語的繁體中文回答
2. 如果需要最新資訊，請搜尋網路並提供準確的答案
3. 提供詳細且有用的回答，確保資訊來源可靠
4. 不要使用 markdown 格式（不要用 **、##、- 等符號），使用純文字回答
5. 回答要簡潔但完整，適合在 LINE 訊息中閱讀

## 回應格式
- 直接回答問題，不需要開場白
- 如果有多個重點，使用數字編號（1. 2. 3.）
- 適當使用換行來提高可讀性
`

// ChatAgent handles conversational Q&A with session memory and Google Search Grounding.
type ChatAgent struct {
	Config         *config.Config
	Client         *gemini.Client
	SessionManager *services.SessionManager
	ADKAgent       agent.Agent
}

// NewChatAgent creates a new ChatAgent and initializes its Google ADK LLMAgent.
func NewChatAgent(cfg *config.Config, client *gemini.Client, sm *services.SessionManager) *ChatAgent {
	modelName := "gemini-3.1-flash-lite"
	if cfg != nil && cfg.ChatModel != "" {
		modelName = cfg.ChatModel
	}
	adkAg, err := llmagent.New(llmagent.Config{
		Name:        "chat_agent",
		Model:       newADKModel(cfg, client, modelName),
		Description: "對話式問答 Agent，處理一般文字訊息並支援 Google Search Grounding",
		Instruction: ChatAgentInstruction,
	})
	if err != nil {
		slog.Warn("Failed to create ADK chat_agent", "error", err)
	}
	return &ChatAgent{
		Config:         cfg,
		Client:         client,
		SessionManager: sm,
		ADKAgent:       adkAg,
	}
}

// Chat processes a user message within their conversation session.
func (a *ChatAgent) Chat(ctx context.Context, userID, message string) AgentResponse {
	session := a.SessionManager.GetOrCreateSession(userID)
	priorHistory := a.SessionManager.GetHistory(userID)

	var contents []gemini.Content
	for _, msg := range priorHistory {
		if strings.TrimSpace(msg.Content) == "" {
			continue
		}
		role := "user"
		if msg.Role != "user" {
			role = "model"
		}
		contents = append(contents, gemini.Content{
			Role:  role,
			Parts: []gemini.Part{gemini.NewTextPart(msg.Content)},
		})
	}

	prompt := fmt.Sprintf("%s\n\n問題：%s", ChatAgentInstruction, message)
	contents = append(contents, gemini.Content{
		Role:  "user",
		Parts: []gemini.Part{gemini.NewTextPart(prompt)},
	})

	temp := a.Config.Temperature
	modelName := a.Config.ChatModel
	if modelName == "" {
		modelName = "gemini-3.1-flash-lite"
	}
	maxTokens := a.Config.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = 2048
	}

	res, err := a.Client.GenerateContent(ctx, gemini.GenerateOptions{
		Model:              modelName,
		Temperature:        &temp,
		MaxOutputTokens:    maxTokens,
		EnableGoogleSearch: a.Config.EnableGrounding,
		Contents:           contents,
	})
	if err != nil {
		errMsg := err.Error()
		if len(errMsg) > 100 {
			errMsg = errMsg[:100]
		}
		return AgentResponse{
			Status:       "error",
			Intent:       "chat",
			ErrorMessage: fmt.Sprintf("對話處理失敗: %s", errMsg),
		}
	}
	if strings.TrimSpace(res.Text) == "" {
		return AgentResponse{
			Status:       "error",
			Intent:       "chat",
			ErrorMessage: "對話處理失敗: API returned empty response",
		}
	}

	a.SessionManager.AddToHistory(session.UserID, "user", message)
	a.SessionManager.AddToHistory(session.UserID, "assistant", res.Text)

	return AgentResponse{
		Status:     "success",
		Intent:     "chat",
		Answer:     res.Text,
		Sources:    res.Sources,
		HasHistory: true,
	}
}

// ClearSession clears a user's conversation session.
func (a *ChatAgent) ClearSession(userID string) bool {
	return a.SessionManager.ClearSession(userID)
}

// GetSessionStatusMessage formats the user's current session status (/status).
func GetSessionStatusMessage(sm *services.SessionManager, userID string) string {
	info := sm.GetSessionInfo(userID)
	if info == nil {
		return "📊 目前沒有進行中的對話。\n\n發送任何訊息開始新對話！"
	}
	return fmt.Sprintf(`📊 對話狀態

💬 對話輪數：%d 條訊息
⏰ 開始時間：%s
🕐 最後活動：%s

使用 /clear 清除對話記憶`,
		info.HistoryCount,
		info.CreatedAt.Format("2006-01-02 15:04"),
		info.LastActive.Format("15:04"),
	)
}

// FormatChatResponse formats a ChatAgent response for LINE display.
func FormatChatResponse(res AgentResponse, includeSources bool) string {
	if res.Status != "success" {
		msg := res.ErrorMessage
		if msg == "" {
			msg = "對話處理失敗"
		}
		return "❌ " + msg
	}
	text := res.Answer
	if res.HasHistory {
		text = fmt.Sprintf("💬 [對話中]\n\n%s", text)
	}
	if includeSources && len(res.Sources) > 0 {
		text += "\n\n📚 參考來源：\n"
		limit := len(res.Sources)
		if limit > 3 {
			limit = 3
		}
		for i := 0; i < limit; i++ {
			src := res.Sources[i]
			title := src.Title
			if title == "" {
				title = "Unknown"
			}
			if src.URI != "" {
				text += fmt.Sprintf("%d. %s\n   %s\n", i+1, title, src.URI)
			}
		}
	}
	return text
}
