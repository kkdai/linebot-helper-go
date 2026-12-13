package agents

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"

	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"github.com/kkdai/linebot-helper-go/internal/loader"
	"github.com/kkdai/linebot-helper-go/internal/redact"
	"github.com/kkdai/linebot-helper-go/internal/services"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
)

// OrchestratorInstruction defines the system prompt for the root ADK Orchestrator agent.
const OrchestratorInstruction = `你是 LINE Bot 的主控 Agent (Orchestrator)。
你的職責是分析用戶訊息的意圖，並將任務分派給適當的專業 Agent。

## 可用的專業 Agent
1. **ChatAgent**: 處理一般對話和問答，支援 Google Search Grounding
2. **ContentAgent**: 處理 URL 內容摘要（網頁、YouTube、PDF）
3. **LocationAgent**: 處理地點搜尋（加油站、停車場、餐廳）
4. **VisionAgent**: 處理圖片分析
5. **GitHubAgent**: 處理 GitHub 相關操作

## 路由規則
- 訊息包含 URL → ContentAgent
- 訊息是 "@g" → GitHubAgent
- 訊息是系統指令 (/clear, /help, /status) → 直接處理
- 收到圖片 → VisionAgent
- 收到位置 → LocationAgent
- 其他文字訊息 → ChatAgent

## 複合任務
如果用戶的訊息包含多個意圖（例如：「幫我找餐廳，然後摘要這篇文章 https://...」），
你應該並行處理多個任務，然後彙整結果。
`

var (
	urlRegex     = regexp.MustCompile(`https?://[^\s<>"{}|\\^\x60\[\]]+`)
	youtubeRegex = regexp.MustCompile(`^https?://(?:www\.)?(?:youtube\.com|youtu\.be|m\.youtube\.com)[^\s]*`)
)

var restaurantKeywords = []string{
	"餐廳", "美食", "好吃", "小吃", "餐酒館", "咖啡廳", "早午餐", "火鍋", "燒肉", "壽司", "拉麵", "牛肉麵", "吃什麼", "點餐", "吃東西",
}

// Orchestrator routes user intents to specialized agents and supports parallel multi-intent execution.
type Orchestrator struct {
	Config        *config.Config
	ChatAgent     *ChatAgent
	ContentAgent  *ContentAgent
	LocationAgent *LocationAgent
	VisionAgent   *VisionAgent
	GitHubAgent   *GitHubAgent
	ADKAgent      agent.Agent
}

// NewOrchestrator creates a new Orchestrator with all specialist agents wired into the Google ADK agent tree.
func NewOrchestrator(cfg *config.Config, client *gemini.Client, sm *services.SessionManager, l *loader.Loader) *Orchestrator {
	if l != nil && l.YouTubeSummarizer == nil {
		l.YouTubeSummarizer = func(ctx context.Context, rawURL, mode string) (string, error) {
			return ai.SummarizeYouTubeVideo(ctx, client, rawURL, mode)
		}
	}
	chatAg := NewChatAgent(cfg, client, sm)
	contentAg := NewContentAgent(cfg, client, l)
	locAg := NewLocationAgent(cfg, client)
	visionAg := NewVisionAgent(cfg, client)
	ghAg := NewGitHubAgent(cfg, client)

	var subAgents []agent.Agent
	for _, a := range []agent.Agent{chatAg.ADKAgent, contentAg.ADKAgent, locAg.ADKAgent, visionAg.ADKAgent, ghAg.ADKAgent} {
		if a != nil {
			subAgents = append(subAgents, a)
		}
	}

	orchModel := "gemini-4-hydrogen"
	if cfg != nil && cfg.OrchestratorModel != "" {
		orchModel = cfg.OrchestratorModel
	}
	rootADK, err := llmagent.New(llmagent.Config{
		Name:        "orchestrator",
		Model:       newADKModel(cfg, client, orchModel),
		Description: "LINE Bot 主控 Agent，負責意圖分析和任務路由",
		Instruction: OrchestratorInstruction,
		SubAgents:   subAgents,
	})
	if err != nil {
		slog.Warn("Failed to create ADK orchestrator", "error", err)
	} else {
		slog.Info("ADK Orchestrator created", "adk_version", ADKVersion, "sub_agents", len(subAgents))
	}

	return &Orchestrator{
		Config:        cfg,
		ChatAgent:     chatAg,
		ContentAgent:  contentAg,
		LocationAgent: locAg,
		VisionAgent:   visionAg,
		GitHubAgent:   ghAg,
		ADKAgent:      rootADK,
	}
}

// DetectIntents detects user intents from a text message.
func (o *Orchestrator) DetectIntents(message string) []Intent {
	var intents []Intent
	msgLower := strings.ToLower(strings.TrimSpace(message))

	switch msgLower {
	case "/clear", "/清除", "/reset", "/重置",
		"/status", "/狀態", "/info",
		"/help", "/幫助", "/說明",
		"/session-stats", "/stats":
		return []Intent{{
			Type:       IntentCommand,
			Confidence: 1.0,
			Data:       map[string]string{"command": msgLower},
		}}
	case "@g":
		return []Intent{{
			Type:       IntentGitHubSummary,
			Confidence: 1.0,
			Data:       map[string]string{},
		}}
	}

	urls := urlRegex.FindAllString(message, -1)
	if len(urls) > 0 {
		for _, u := range urls {
			if youtubeRegex.MatchString(u) {
				intents = append(intents, Intent{
					Type:       IntentYouTubeSummary,
					Confidence: 0.95,
					Data:       map[string]string{"url": u},
				})
			} else {
				intents = append(intents, Intent{
					Type:       IntentURLSummary,
					Confidence: 0.95,
					Data:       map[string]string{"url": u},
				})
			}
		}
	}

	if len(intents) == 0 {
		for _, kw := range restaurantKeywords {
			if strings.Contains(msgLower, kw) {
				intents = append(intents, Intent{
					Type:       IntentRestaurantSearch,
					Confidence: 0.9,
					Data:       map[string]string{"message": message},
				})
				break
			}
		}
	}

	if len(intents) == 0 {
		intents = append(intents, Intent{
			Type:       IntentChat,
			Confidence: 0.9,
			Data:       map[string]string{"message": message},
		})
	}

	return intents
}

// ProcessText detects intents from a text message and executes them (in parallel if multiple).
func (o *Orchestrator) ProcessText(ctx context.Context, userID, message, mode string) OrchestratorResult {
	if mode == "" {
		mode = "normal"
	}
	intents := o.DetectIntents(message)
	slog.Info("Detected intents", "count", len(intents), "user_id", redact.UserID(userID))

	responses := make([]AgentResponse, len(intents))
	if len(intents) == 1 {
		responses[0] = o.routeIntent(ctx, userID, intents[0], mode)
	} else if len(intents) > 1 {
		var wg sync.WaitGroup
		for i, in := range intents {
			wg.Add(1)
			go func(idx int, intent Intent) {
				defer wg.Done()
				responses[idx] = o.routeIntent(ctx, userID, intent, mode)
			}(i, in)
		}
		wg.Wait()
	}

	allSuccess := len(responses) > 0
	for _, r := range responses {
		if r.Status != "success" {
			allSuccess = false
			break
		}
	}

	return OrchestratorResult{
		Success:   allSuccess,
		Responses: responses,
		Intents:   intents,
	}
}

func (o *Orchestrator) routeIntent(ctx context.Context, userID string, intent Intent, mode string) AgentResponse {
	switch intent.Type {
	case IntentCommand:
		return o.handleCommand(userID, intent.Data["command"])

	case IntentGitHubSummary:
		res := o.GitHubAgent.GetIssuesSummary(ctx)
		res.Intent = "github"
		return res

	case IntentYouTubeSummary:
		u := intent.Data["url"]
		ytMode := mode
		if ytMode == "detailed" {
			ytMode = "detail"
		}
		if ytMode != "normal" && ytMode != "detail" && ytMode != "twitter" {
			ytMode = "normal"
		}
		res := o.ContentAgent.SummarizeYouTube(ctx, u, ytMode)
		res.Intent = "youtube"
		res.URL = u
		return res

	case IntentURLSummary:
		u := intent.Data["url"]
		res := o.ContentAgent.ProcessURL(ctx, u, mode, "normal")
		res.Intent = "url"
		return res

	case IntentRestaurantSearch:
		rawLoc, ok := o.ChatAgent.SessionManager.GetMetadata(userID, "last_location")
		locMap, isMap := rawLoc.(map[string]any)
		if !ok || !isMap {
			return AgentResponse{
				Status:       "success",
				Intent:       "restaurant_search",
				Response:     "📍 偵測到您想要尋找美食！請點選下方按鈕或加號傳送您的『位置資訊』，我將利用 Google Maps Grounding 與 Gemini Batch API 為您進行深度評論與菜色分析！",
				NeedLocation: true,
			}
		}
		lat, _ := locMap["latitude"].(float64)
		lng, _ := locMap["longitude"].(float64)
		addr, _ := locMap["address"].(string)

		res := o.LocationAgent.Search(ctx, lat, lng, "restaurant", "")
		res.Intent = "restaurant_search"
		res.Latitude = lat
		res.Longitude = lng
		res.Address = addr
		res.HasLocation = true
		return res

	case IntentChat:
		res := o.ChatAgent.Chat(ctx, userID, intent.Data["message"])
		res.Intent = "chat"
		return res

	default:
		return AgentResponse{
			Status:       "error",
			Intent:       string(intent.Type),
			ErrorMessage: fmt.Sprintf("Unknown intent type: %s", intent.Type),
		}
	}
}

const helpText = `🤖 智能助手 (ADK Orchestrator)

💬 對話功能
發送任何問題，我會自動搜尋網路並提供詳細回答。
支援連續對話，我會記住我們的對話內容！

🔗 內容摘要
發送任何網址，我會自動擷取並摘要內容。
• 網頁文章
• YouTube 影片
• PDF 文件

📍 位置服務
發送你的位置，可以搜尋附近的：
• ⛽ 加油站
• 🅿️ 停車場
• 🍴 餐廳

🖼️ 圖片分析
發送圖片，我會分析圖片內容。

⚡ 特殊指令
/clear - 清除對話記憶
/status - 查看對話狀態
/stats - 查看 Session 統計
/help - 顯示此說明
@g - GitHub Issues 摘要

提示：對話會在 30 分鐘無互動後自動過期。`

func (o *Orchestrator) handleCommand(userID, command string) AgentResponse {
	switch command {
	case "/clear", "/清除", "/reset", "/重置":
		if o.ChatAgent.ClearSession(userID) {
			return AgentResponse{
				Status:   "success",
				Intent:   "command",
				Response: "✅ 對話已重置\n\n你可以開始新的對話了！",
			}
		}
		return AgentResponse{
			Status:   "success",
			Intent:   "command",
			Response: "📊 目前沒有進行中的對話。\n\n發送任何訊息開始新對話！",
		}

	case "/status", "/狀態", "/info":
		return AgentResponse{
			Status:   "success",
			Intent:   "command",
			Response: GetSessionStatusMessage(o.ChatAgent.SessionManager, userID),
		}

	case "/help", "/幫助", "/說明":
		return AgentResponse{
			Status:   "success",
			Intent:   "command",
			Response: helpText,
		}

	case "/session-stats", "/stats":
		if o.ChatAgent.SessionManager != nil {
			stats := o.ChatAgent.SessionManager.GetStats()
			text := fmt.Sprintf(`📈 Session 統計資訊

👥 活躍對話數：%d
💬 總訊息數：%d
⏱️ 最舊對話：%.1f 分鐘
🧹 清理次數：%d
🗑️ 已清理對話：%d`,
				stats.ActiveSessions,
				stats.TotalMessages,
				stats.OldestSessionAgeMinutes,
				stats.CleanupRuns,
				stats.SessionsCleaned,
			)
			return AgentResponse{
				Status:   "success",
				Intent:   "command",
				Response: text,
			}
		}
		return AgentResponse{
			Status:   "success",
			Intent:   "command",
			Response: "📊 Session 管理器未啟用",
		}

	default:
		return AgentResponse{
			Status:       "error",
			Intent:       "command",
			ErrorMessage: fmt.Sprintf("Unknown command: %s", command),
		}
	}
}

// ProcessImage analyzes an image using standard vision.
func (o *Orchestrator) ProcessImage(ctx context.Context, imageData []byte, prompt string) OrchestratorResult {
	res := o.VisionAgent.Analyze(ctx, imageData, prompt)
	res.Intent = "image"
	return OrchestratorResult{
		Success:   res.Status == "success",
		Responses: []AgentResponse{res},
		Intents:   []Intent{{Type: IntentImageAnalysis, Confidence: 1.0}},
	}
}

// ProcessImageAgentic analyzes an image using Agentic Vision.
func (o *Orchestrator) ProcessImageAgentic(ctx context.Context, imageData []byte, prompt string) OrchestratorResult {
	res := o.VisionAgent.AnalyzeAgentic(ctx, imageData, prompt)
	res.Intent = "image"
	return OrchestratorResult{
		Success:   res.Status == "success",
		Responses: []AgentResponse{res},
		Intents:   []Intent{{Type: IntentImageAnalysis, Confidence: 1.0}},
	}
}

// ProcessLocation searches for nearby places around (latitude, longitude).
func (o *Orchestrator) ProcessLocation(ctx context.Context, latitude, longitude float64, placeType string) OrchestratorResult {
	res := o.LocationAgent.Search(ctx, latitude, longitude, placeType, "")
	res.Intent = "location"
	return OrchestratorResult{
		Success:   res.Status == "success",
		Responses: []AgentResponse{res},
		Intents:   []Intent{{Type: IntentLocationSearch, Confidence: 1.0, Data: map[string]string{"place_type": placeType}}},
	}
}

// FormatOrchestratorResponse formats an OrchestratorResult into a single display string.
func FormatOrchestratorResponse(result OrchestratorResult) string {
	if len(result.Responses) == 0 {
		return "❌ 無法處理您的請求"
	}

	if len(result.Responses) == 1 {
		resp := result.Responses[0]
		if resp.Status != "success" {
			msg := resp.ErrorMessage
			if msg == "" {
				msg = "處理失敗"
			}
			return "❌ " + msg
		}

		switch resp.Intent {
		case "command":
			return resp.Response
		case "chat":
			return FormatChatResponse(resp, true)
		case "url", "youtube":
			return FormatContentResponse(resp, true)
		case "location":
			return FormatLocationResponse(resp)
		case "restaurant_search":
			if resp.HasLocation {
				return FormatLocationResponse(resp)
			}
			return resp.Response
		case "image":
			return FormatVisionResponse(resp)
		case "github":
			return FormatGitHubResponse(resp)
		default:
			if resp.Response != "" {
				return resp.Response
			}
			return resp.Content
		}
	}

	var parts []string
	for i, resp := range result.Responses {
		if resp.Status == "success" {
			switch resp.Intent {
			case "url", "youtube":
				parts = append(parts, FormatContentResponse(resp, true))
			case "chat":
				parts = append(parts, FormatChatResponse(resp, false))
			default:
				text := resp.Content
				if text == "" {
					text = resp.Response
				}
				parts = append(parts, text)
			}
		} else {
			msg := resp.ErrorMessage
			if msg == "" {
				msg = "失敗"
			}
			parts = append(parts, fmt.Sprintf("❌ 任務 %d: %s", i+1, msg))
		}
	}
	return strings.Join(parts, "\n\n---\n\n")
}
