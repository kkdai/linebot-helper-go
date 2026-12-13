package voice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
)

const (
	DefaultVoiceModel  = "gemini-3.8-live"
	DefaultVoiceName   = "Aoede"
	VoiceResumeTTL     = 900 * time.Second
	DelegateTimeout    = 2 * time.Minute
	DefaultToolTimeout = 15 * time.Second

	// Handsfree automatic VAD parameters sent in setup.realtimeInputConfig.automaticActivityDetection.
	// Background noise can prevent Gemini Live from ever detecting end-of-speech when VAD fields are
	// omitted or END_SENSITIVITY_LOW is used, so both default and noisy ("low") modes always use
	// END_SENSITIVITY_HIGH with an 800 ms silence window. Noisy ("low") mode lowers only
	// startOfSpeechSensitivity to reduce false triggers and widens prefixPaddingMs to 300 ms so
	// speech onset is not clipped.
	HandsfreePrefixPaddingDefaultMs = 200
	HandsfreePrefixPaddingLowVADMs  = 300
	HandsfreeSilenceDurationMs      = 800
)

// Turn represents one completed user-AI voice conversation turn.
type Turn struct {
	UserSpeech string
	AIResponse string
}

// BuildVoiceTools returns the Gemini Live tool declarations (Google Search + delegate_to_assistant + search_nearby_places).
func BuildVoiceTools() []map[string]any {
	return []map[string]any{
		{
			"googleSearch": map[string]any{},
		},
		{
			"functionDeclarations": []map[string]any{
				{
					"name": "delegate_to_assistant",
					"description": "把需要較長時間的任務（摘要網頁、YouTube 影片、PDF、深入研究問題等）" +
						"轉交給文字助手背景處理，結果會自動推送到使用者的 LINE 聊天室。" +
						"呼叫後請口頭告訴使用者：任務已受理，結果稍後會出現在聊天室。",
					"parameters": map[string]any{
						"type": "OBJECT",
						"properties": map[string]any{
							"request": map[string]any{
								"type":        "STRING",
								"description": "要轉交的完整任務描述（含網址等必要資訊）",
							},
						},
						"required": []string{"request"},
					},
				},
				{
					"name":        "search_nearby_places",
					"description": "查詢使用者目前位置附近的地點（餐廳、停車場、加油站）。使用者的座標由系統自動帶入，不需要提供。",
					"parameters": map[string]any{
						"type": "OBJECT",
						"properties": map[string]any{
							"place_type": map[string]any{
								"type":        "STRING",
								"enum":        []string{"restaurant", "parking", "gas_station"},
								"description": "地點類型",
							},
							"custom_query": map[string]any{
								"type":        "STRING",
								"description": "自訂查詢語句（例如「附近的日式拉麵店」），可省略",
							},
						},
					},
				},
			},
		},
	}
}

// BuildSystemInstruction constructs the system instruction for the voice assistant, injecting user coordinates if provided.
func BuildSystemInstruction(lat, lng *float64) string {
	locationInfo := "使用者未提供位置資訊，地點查詢時請請求使用者口述位置"
	if lat != nil && lng != nil && (*lat != 0 || *lng != 0) {
		locationInfo = fmt.Sprintf("使用者目前位置：緯度 %.6f，經度 %.6f", *lat, *lng)
	}
	return fmt.Sprintf(`你是一個整合多種工具的語音助手，透過 LINE Bot 服務使用者。

%s

你可以：
- 查詢附近地點（使用 search_nearby_places 工具查詢餐廳、停車場、加油站等）
- 回答一般問題與天氣、交通等即時資訊（搭配 Google Search）
- 摘要網頁、YouTube 影片或 PDF 等需要較長時間的任務：使用 delegate_to_assistant
  工具轉交給文字助手，並告訴使用者結果稍後會出現在 LINE 聊天室

請用繁體中文回應，語氣自然口語，適合直接用語音播放。不要使用條列符號或 markdown 格式，改用自然的說話方式。每次回應控制在 50 字以內。`, locationInfo)
}

// BuildLiveSetupMessage builds the initial BidiGenerateContent setup payload.
func BuildLiveSetupMessage(model, systemInstruction string, handsfree bool, tools []map[string]any, resumeHandle, vadSensitivity string) map[string]any {
	if model == "" {
		model = DefaultVoiceModel
	}
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}

	resumption := map[string]any{}
	if resumeHandle != "" {
		resumption["handle"] = resumeHandle
	}

	setup := map[string]any{
		"model":             model,
		"sessionResumption": resumption,
		"contextWindowCompression": map[string]any{
			"slidingWindow": map[string]any{},
		},
		"generationConfig": map[string]any{
			"responseModalities": []string{"AUDIO"},
			"speechConfig": map[string]any{
				"voiceConfig": map[string]any{
					"prebuiltVoiceConfig": map[string]any{
						"voiceName": DefaultVoiceName,
					},
				},
			},
		},
		"outputAudioTranscription": map[string]any{},
		"inputAudioTranscription":  map[string]any{},
		"systemInstruction": map[string]any{
			"role": "system",
			"parts": []map[string]any{
				{"text": systemInstruction},
			},
		},
	}

	if len(tools) > 0 {
		setup["tools"] = tools
	}

	if !handsfree {
		setup["realtimeInputConfig"] = map[string]any{
			"automaticActivityDetection": map[string]any{
				"disabled": true,
			},
		}
	} else if vadSensitivity == "low" {
		setup["realtimeInputConfig"] = map[string]any{
			"automaticActivityDetection": map[string]any{
				"startOfSpeechSensitivity": "START_SENSITIVITY_LOW",
				"endOfSpeechSensitivity":   "END_SENSITIVITY_HIGH",
				"prefixPaddingMs":          HandsfreePrefixPaddingLowVADMs,
				"silenceDurationMs":        HandsfreeSilenceDurationMs,
			},
		}
	} else {
		setup["realtimeInputConfig"] = map[string]any{
			"automaticActivityDetection": map[string]any{
				"startOfSpeechSensitivity": "START_SENSITIVITY_HIGH",
				"endOfSpeechSensitivity":   "END_SENSITIVITY_HIGH",
				"prefixPaddingMs":          HandsfreePrefixPaddingDefaultMs,
				"silenceDurationMs":        HandsfreeSilenceDurationMs,
			},
		}
	}

	return map[string]any{"setup": setup}
}

// FormatSessionSummary formats all completed voice turns into a single LINE message (max 4500 runes).
func FormatSessionSummary(turns []Turn) string {
	if len(turns) == 0 {
		return ""
	}
	lines := []string{fmt.Sprintf("🎤 語音對話摘要（共 %d 輪）", len(turns))}
	for i, t := range turns {
		lines = append(lines, fmt.Sprintf("\n%d. 你：%s\n   🤖：%s", i+1, t.UserSpeech, t.AIResponse))
	}
	text := strings.Join(lines, "\n")
	runes := []rune(text)
	if len(runes) > 4500 {
		text = string(runes[:4400]) + "\n\n... (訊息過長，已截斷)"
	}
	return text
}

// ToolHandler executes a Gemini Live function call.
type ToolHandler func(ctx context.Context, name string, args map[string]any) map[string]any

// MakeToolHandler creates a ToolHandler with injected user coordinates, Gemini client for Maps Grounding, and delegate callback.
// The delegateFn is responsible for spawning and tracking any background goroutine using the provided context.
func MakeToolHandler(
	lat, lng *float64,
	geminiClient *gemini.Client,
	delegateFn func(ctx context.Context, request string),
	searchOverride func(ctx context.Context, lat, lng float64, placeType, customQuery string) map[string]any,
) ToolHandler {
	return func(ctx context.Context, name string, args map[string]any) map[string]any {
		toolCtx, cancel := context.WithTimeout(ctx, DefaultToolTimeout)
		defer cancel()

		switch name {
		case "delegate_to_assistant":
			reqStr, _ := args["request"].(string)
			reqStr = strings.TrimSpace(reqStr)
			if delegateFn == nil || reqStr == "" {
				return map[string]any{
					"status":        "error",
					"error_message": "目前無法轉交任務",
				}
			}
			delegateFn(toolCtx, reqStr)
			return map[string]any{
				"status":  "accepted",
				"message": "任務已受理，結果將推送到 LINE 聊天室",
			}

		case "search_nearby_places":
			if lat == nil || lng == nil {
				return map[string]any{
					"status":        "error",
					"error_message": "沒有使用者座標，請改用 Google Search 或請使用者口述位置",
				}
			}
			placeType, _ := args["place_type"].(string)
			if placeType == "" {
				placeType = "restaurant"
			}
			customQuery, _ := args["custom_query"].(string)

			if searchOverride != nil {
				return searchOverride(toolCtx, *lat, *lng, placeType, customQuery)
			}
			res := ai.SearchNearbyPlaces(toolCtx, geminiClient, *lat, *lng, placeType, customQuery, "zh-TW")
			if res.Status != "success" {
				return map[string]any{
					"status":        "error",
					"error_message": res.ErrorMessage,
				}
			}
			return map[string]any{
				"status":     "success",
				"places":     res.Places,
				"place_type": res.PlaceType,
				"latitude":   res.Latitude,
				"longitude":  res.Longitude,
			}

		default:
			return map[string]any{
				"status":        "error",
				"error_message": fmt.Sprintf("未知的工具：%s", name),
			}
		}
	}
}
