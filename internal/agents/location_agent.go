package agents

import (
	"context"
	"log/slog"

	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
)

// LocationAgentInstruction defines the system prompt for LocationAgent.
const LocationAgentInstruction = `你是地點搜尋專家，專門協助用戶找到附近的地點。

## 工作流程
1. 接收用戶的位置（經緯度）
2. 根據用戶需求搜尋附近地點（加油站、停車場、餐廳等）
3. 使用 Google Maps Grounding 取得最新資訊
4. 回傳格式化的搜尋結果

## 回應原則
- 使用台灣用語的繁體中文
- 提供實用的地點資訊（名稱、地址、距離）
- 適合在 LINE 訊息中閱讀
`

// LocationAgent handles Google Maps Grounding place searches.
type LocationAgent struct {
	Config   *config.Config
	Client   *gemini.Client
	ADKAgent agent.Agent
}

type locationToolArgs struct {
	Latitude    float64 `json:"latitude"`
	Longitude   float64 `json:"longitude"`
	PlaceType   string  `json:"place_type"`
	CustomQuery string  `json:"custom_query,omitempty"`
}

type locationToolResult struct {
	Status string `json:"status"`
	Places string `json:"places"`
}

// NewLocationAgent creates a new LocationAgent and initializes its Google ADK LLMAgent.
func NewLocationAgent(cfg *config.Config, client *gemini.Client) *LocationAgent {
	la := &LocationAgent{
		Config: cfg,
		Client: client,
	}
	modelName := "gemini-3.1-flash-lite"
	if cfg != nil && cfg.FastModel != "" {
		modelName = cfg.FastModel
	}

	var adkTools []tool.Tool
	if mapsTool, err := functiontool.New(functiontool.Config{
		Name:        "search_nearby_places",
		Description: "Search for nearby places using Google Maps Grounding",
	}, func(ctx agent.ToolContext, args locationToolArgs) (locationToolResult, error) {
		res := la.Search(ctx, args.Latitude, args.Longitude, args.PlaceType, args.CustomQuery)
		return locationToolResult{Status: res.Status, Places: res.Places}, nil
	}); err == nil {
		adkTools = append(adkTools, mapsTool)
	}

	adkAg, err := llmagent.New(llmagent.Config{
		Name:        "location_agent",
		Model:       newADKModel(cfg, client, modelName),
		Description: "地點搜尋 Agent，使用 Google Maps Grounding 搜尋附近地點",
		Instruction: LocationAgentInstruction,
		Tools:       adkTools,
	})
	if err != nil {
		slog.Warn("Failed to create ADK location_agent", "error", err)
	}
	la.ADKAgent = adkAg
	return la
}

// Search searches for nearby places around (latitude, longitude).
func (a *LocationAgent) Search(ctx context.Context, latitude, longitude float64, placeType, customQuery string) AgentResponse {
	if !a.Config.EnableMapsGrounding {
		return AgentResponse{
			Status:       "error",
			Intent:       "location",
			ErrorMessage: "Maps 搜尋功能已停用",
		}
	}
	res := ai.SearchNearbyPlaces(ctx, a.Client, latitude, longitude, placeType, customQuery, "zh-TW")
	if res.Status != "success" {
		return AgentResponse{
			Status:       "error",
			Intent:       "location",
			ErrorMessage: res.ErrorMessage,
		}
	}
	return AgentResponse{
		Status:          "success",
		Intent:          "location",
		Places:          res.Places,
		Latitude:        res.Latitude,
		Longitude:       res.Longitude,
		RestaurantNames: res.RestaurantNames,
	}
}

// FormatLocationResponse formats a LocationAgent response for display.
func FormatLocationResponse(res AgentResponse) string {
	if res.Status != "success" {
		msg := res.ErrorMessage
		if msg == "" {
			msg = "搜尋失敗"
		}
		return "❌ " + msg
	}
	if res.Places == "" {
		return "找不到附近地點"
	}
	return res.Places
}
