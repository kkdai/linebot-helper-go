package agents

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
)

// VisionAgentInstruction defines the system prompt for VisionAgent.
const VisionAgentInstruction = `你是圖片分析專家，專門分析和描述圖片內容。

## 工作流程
1. 接收用戶上傳的圖片
2. 使用 Gemini 視覺模型分析圖片
3. 提供詳細的圖片描述

## 回應原則
- 使用台灣用語的繁體中文
- 描述要詳細但簡潔
- 識別圖片中的文字、物品、人物、場景
- 適合在 LINE 訊息中閱讀
`

// VisionAgent handles image analysis (standard and Agentic Vision).
type VisionAgent struct {
	Config   *config.Config
	Client   *gemini.Client
	ADKAgent agent.Agent
}

// NewVisionAgent creates a new VisionAgent and initializes its Google ADK LLMAgent.
func NewVisionAgent(cfg *config.Config, client *gemini.Client) *VisionAgent {
	modelName := "gemini-3.1-flash-lite"
	if cfg != nil && cfg.ChatModel != "" {
		modelName = cfg.ChatModel
	}
	adkAg, err := llmagent.New(llmagent.Config{
		Name:        "vision_agent",
		Model:       newADKModel(cfg, client, modelName),
		Description: "圖片分析 Agent，使用 Gemini 視覺模型分析圖片內容",
		Instruction: VisionAgentInstruction,
	})
	if err != nil {
		slog.Warn("Failed to create ADK vision_agent", "error", err)
	}
	return &VisionAgent{
		Config:   cfg,
		Client:   client,
		ADKAgent: adkAg,
	}
}

// Analyze analyzes an image using standard Gemini multimodal vision.
func (a *VisionAgent) Analyze(ctx context.Context, imageData []byte, prompt string) AgentResponse {
	analysis, err := ai.AnalyzeImage(ctx, a.Client, imageData, prompt)
	if err != nil {
		errMsg := err.Error()
		if len(errMsg) > 100 {
			errMsg = errMsg[:100]
		}
		return AgentResponse{
			Status:       "error",
			Intent:       "image",
			ErrorMessage: fmt.Sprintf("無法分析圖片: %s", errMsg),
		}
	}
	return AgentResponse{
		Status:   "success",
		Intent:   "image",
		Analysis: analysis,
	}
}

// AnalyzeAgentic analyzes an image using Agentic Vision with code execution.
func (a *VisionAgent) AnalyzeAgentic(ctx context.Context, imageData []byte, prompt string) AgentResponse {
	analysis, images, err := ai.AnalyzeImageAgentic(ctx, a.Client, imageData, prompt)
	if err != nil {
		errMsg := err.Error()
		if len(errMsg) > 100 {
			errMsg = errMsg[:100]
		}
		return AgentResponse{
			Status:       "error",
			Intent:       "image",
			ErrorMessage: fmt.Sprintf("Agentic Vision 分析失敗: %s", errMsg),
		}
	}
	return AgentResponse{
		Status:   "success",
		Intent:   "image",
		Analysis: analysis,
		Images:   images,
	}
}

// FormatVisionResponse formats a VisionAgent response for display.
func FormatVisionResponse(res AgentResponse) string {
	if res.Status != "success" {
		msg := res.ErrorMessage
		if msg == "" {
			msg = "圖片分析失敗"
		}
		return "❌ " + msg
	}
	analysis := res.Analysis
	if analysis == "" {
		analysis = "無法分析圖片"
	}
	return fmt.Sprintf("🖼️ 圖片分析結果\n\n%s", analysis)
}
