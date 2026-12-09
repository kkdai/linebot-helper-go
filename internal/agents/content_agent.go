package agents

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"github.com/kkdai/linebot-helper-go/internal/loader"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
)

// ContentAgentInstruction defines the system prompt for ContentAgent.
const ContentAgentInstruction = `你是內容摘要專家，專門處理網頁、影片和文件的摘要。

## 工作流程
1. 接收 URL 後，判斷內容類型（網頁、YouTube、PDF）
2. 使用適當的工具載入內容
3. 生成繁體中文摘要
4. 回傳格式化的結果

## 回應原則
- 使用台灣用語的繁體中文
- 摘要要簡潔但完整
- 包含關鍵重點和 hashtag
- 適合在 LINE 訊息中閱讀
`

// ContentAgent handles URL and YouTube content loading and summarization.
type ContentAgent struct {
	Config   *config.Config
	Client   *gemini.Client
	Loader   *loader.Loader
	ADKAgent agent.Agent
}

type urlToolArgs struct {
	URL  string `json:"url"`
	Mode string `json:"mode,omitempty"`
}

type urlToolResult struct {
	Status  string `json:"status"`
	Content string `json:"content"`
}

// NewContentAgent creates a new ContentAgent and initializes its Google ADK LLMAgent with function tools.
func NewContentAgent(cfg *config.Config, client *gemini.Client, l *loader.Loader) *ContentAgent {
	ca := &ContentAgent{
		Config: cfg,
		Client: client,
		Loader: l,
	}
	modelName := "gemini-3.1-flash-lite"
	if cfg != nil && cfg.FastModel != "" {
		modelName = cfg.FastModel
	}

	var adkTools []tool.Tool
	if loadTool, err := functiontool.New(functiontool.Config{
		Name:        "load_url_content",
		Description: "Load content from a web URL, YouTube video, or PDF document",
	}, func(ctx agent.ToolContext, args urlToolArgs) (urlToolResult, error) {
		res := ca.ProcessURL(ctx, args.URL, args.Mode, "normal")
		return urlToolResult{Status: res.Status, Content: res.Content}, nil
	}); err == nil {
		adkTools = append(adkTools, loadTool)
	}

	if ytTool, err := functiontool.New(functiontool.Config{
		Name:        "summarize_youtube_video",
		Description: "Summarize a YouTube video URL in Traditional Chinese",
	}, func(ctx agent.ToolContext, args urlToolArgs) (urlToolResult, error) {
		res := ca.SummarizeYouTube(ctx, args.URL, args.Mode)
		return urlToolResult{Status: res.Status, Content: res.Summary}, nil
	}); err == nil {
		adkTools = append(adkTools, ytTool)
	}

	adkAg, err := llmagent.New(llmagent.Config{
		Name:        "content_agent",
		Model:       newADKModel(cfg, client, modelName),
		Description: "內容摘要 Agent，處理網頁、YouTube 和 PDF 的摘要",
		Instruction: ContentAgentInstruction,
		Tools:       adkTools,
	})
	if err != nil {
		slog.Warn("Failed to create ADK content_agent", "error", err)
	}
	ca.ADKAgent = adkAg
	return ca
}

// ProcessURL loads and summarizes a URL.
func (a *ContentAgent) ProcessURL(ctx context.Context, rawURL, mode, youtubeMode string) AgentResponse {
	if mode == "" {
		mode = "normal"
	}
	if youtubeMode == "" {
		youtubeMode = "normal"
	}
	loaded := a.Loader.LoadURLContent(ctx, rawURL, youtubeMode)
	if loaded.Status != "success" {
		return AgentResponse{
			Status:       "error",
			Intent:       "url",
			URL:          rawURL,
			ErrorMessage: loaded.ErrorMessage,
		}
	}
	if loaded.ContentType == "youtube" {
		return AgentResponse{
			Status:      "success",
			Intent:      "url",
			Content:     loaded.Content,
			ContentType: "youtube",
			URL:         rawURL,
			Mode:        youtubeMode,
		}
	}

	summary, err := ai.SummarizeText(ctx, a.Client, loaded.Content, mode)
	if err != nil {
		return AgentResponse{
			Status:       "error",
			Intent:       "url",
			URL:          rawURL,
			ErrorMessage: err.Error(),
		}
	}
	return AgentResponse{
		Status:      "success",
		Intent:      "url",
		Content:     summary,
		ContentType: loaded.ContentType,
		URL:         rawURL,
		Mode:        mode,
	}
}

// SummarizeYouTube summarizes a YouTube video URL.
func (a *ContentAgent) SummarizeYouTube(ctx context.Context, youtubeURL, mode string) AgentResponse {
	if mode == "" {
		mode = "normal"
	}
	summary, err := ai.SummarizeYouTubeVideo(ctx, a.Client, youtubeURL, mode)
	if err != nil {
		errMsg := err.Error()
		return AgentResponse{
			Status:       "error",
			Intent:       "youtube",
			URL:          youtubeURL,
			Mode:         mode,
			ErrorMessage: errMsg,
		}
	}
	return AgentResponse{
		Status:  "success",
		Intent:  "youtube",
		Summary: summary,
		Content: summary,
		URL:     youtubeURL,
		Mode:    mode,
	}
}

// FormatContentResponse formats a ContentAgent response for display.
func FormatContentResponse(res AgentResponse, includeURL bool) string {
	if res.Status != "success" {
		msg := res.ErrorMessage
		if msg == "" {
			msg = "處理失敗"
		}
		return "❌ " + msg
	}
	text := res.Content
	if text == "" {
		text = res.Summary
	}
	if includeURL && res.URL != "" {
		text = fmt.Sprintf("%s\n\n%s", res.URL, text)
	}
	return text
}
