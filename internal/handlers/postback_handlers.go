package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kkdai/linebot-helper-go/internal/agents"
	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/line"
	"github.com/kkdai/linebot-helper-go/internal/services"
)

func (s *Server) handlePostbackEvent(ctx context.Context, event line.WebhookEvent) {
	if event.Postback == nil {
		return
	}
	userID := event.Source.UserID
	var data map[string]any
	if err := json.Unmarshal([]byte(event.Postback.Data), &data); err != nil {
		return
	}
	action, _ := data["action"].(string)

	switch action {
	case "search_nearby":
		s.handleMapSearchPostback(ctx, event, data, userID)
	case "foodie_deep_analysis":
		s.handleFoodieDeepAnalysisPostback(ctx, event, data, userID)
	case "specific_foodie_deep_analysis":
		s.handleSpecificFoodieDeepAnalysisPostback(ctx, event, data, userID)
	case "image_analyze":
		s.handleImageAnalyzePostback(ctx, event, data, userID)
	case "youtube_summary":
		s.handleYouTubeSummaryPostback(ctx, event, data, userID)
	case "read_aloud":
		s.handleReadAloudPostback(ctx, event, data, userID)
	case "save_bookmark":
		s.handleBookmarkSavePostback(ctx, event, data, userID)
	case "delete_bookmark":
		s.handleBookmarkDeletePostback(ctx, event, data, userID)
	case "research_report":
		s.handleResearchReportPostback(ctx, event, data, userID)
	}
}

func toFloat(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	default:
		return 0, false
	}
}

func (s *Server) handleMapSearchPostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	placeType, _ := data["place_type"].(string)
	lat, okLat := toFloat(data["latitude"])
	lng, okLng := toFloat(data["longitude"])

	if placeType == "" || !okLat || !okLng {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "❌ 位置資訊不完整，請重新傳送位置。", nil)
		return
	}

	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🔍 搜尋中，請稍候...", nil)

	res := s.Orchestrator.LocationAgent.Search(ctx, lat, lng, placeType, "")
	respText := agents.FormatLocationResponse(res)

	var qr *line.QuickReply
	if placeType == "restaurant" && res.Status == "success" && len(res.RestaurantNames) > 0 {
		var items []line.QuickReplyItem
		limit := len(res.RestaurantNames)
		if limit > 3 {
			limit = 3
		}
		for _, name := range res.RestaurantNames[:limit] {
			cleanLabel := name
			runes := []rune(cleanLabel)
			if len(runes) > 10 {
				cleanLabel = string(runes[:9]) + "…"
			}
			b, _ := json.Marshal(map[string]string{
				"action":          "specific_foodie_deep_analysis",
				"restaurant_name": name,
			})
			items = append(items, line.NewPostbackButton(
				fmt.Sprintf("🍴 分析 %s", cleanLabel),
				string(b),
				fmt.Sprintf("🔍 進行「%s」深度評論與招牌菜色分析", name),
			))
		}
		qr = line.NewQuickReply(items...)
	}

	if userID != "" {
		_ = s.LineClient.PushText(ctx, userID, respText, qr)
	}
}

func (s *Server) resolveWebhookDomain() string {
	if s.Config.WebhookDomain != "" {
		return s.Config.WebhookDomain
	}
	baseURL := s.getAppBaseURL()
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return ""
}

func (s *Server) handleSpecificFoodieDeepAnalysisPostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	restaurantName, _ := data["restaurant_name"].(string)
	if restaurantName == "" || userID == "" {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "❌ 餐廳資訊不完整。", nil)
		return
	}

	if s.BatchService != nil {
		jobs, _ := s.BatchService.ListBatchJobs(ctx)
		prefix := fmt.Sprintf("FoodieAnalysis_%s_", userID)
		for _, j := range jobs {
			if strings.HasPrefix(j.DisplayName, prefix) &&
				!strings.Contains(j.State, "JOB_STATE_SUCCEEDED") &&
				!strings.Contains(j.State, "JOB_STATE_FAILED") {
				_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⏳ 您的深度分析任務正在執行中，請耐心等候結果送達。", nil)
				return
			}
		}
	}

	ackText := fmt.Sprintf("🔍 收到！正在為您對「%s」進行深度評論與招牌菜色大數據分析，大約需要 1-2 分鐘，請稍候...", restaurantName)
	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, ackText, nil)
	go s.runSpecificRestaurantAnalysisBackground(context.Background(), userID, restaurantName, userID)
}

func (s *Server) handleFoodieDeepAnalysisPostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	lat, okLat := toFloat(data["latitude"])
	lng, okLng := toFloat(data["longitude"])
	if !okLat || !okLng || userID == "" {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "❌ 位置資訊不完整，請重新傳送位置。", nil)
		return
	}

	ackText := "⏳ 正在為您搜集附近餐廳的 50+ 則最新評論，並建立 Gemini Batch API 批次大數據分析任務。\n\n本分析包含招牌菜推薦、整體口味與雷點摘要，預計需要 1~2 分鐘，分析完成後我會主動將專屬報告推播給您！"
	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, ackText, nil)
	go s.runFoodieDeepAnalysisBackground(context.Background(), userID, lat, lng)
}

func (s *Server) runFoodieDeepAnalysisBackground(ctx context.Context, userID string, lat, lng float64) {
	restaurants, err := ai.GetNearbyRestaurantsForBatch(ctx, s.GeminiClient, lat, lng, 1, "zh-TW")
	if err != nil {
		_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("⚠️ 搜尋餐廳失敗: %v", err), nil)
		return
	}
	if len(restaurants) == 0 {
		_ = s.LineClient.PushText(ctx, userID, "⚠️ 附近似乎沒有找到合適的餐廳進行深度分析。", nil)
		return
	}

	subRes := s.BatchService.SubmitRestaurantBatchJob(
		ctx,
		userID,
		map[string]float64{"latitude": lat, "longitude": lng},
		restaurants,
		s.resolveWebhookDomain(),
	)
	if subRes.Status != "success" {
		_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("❌ %s", subRes.ErrorMessage), nil)
	}
}

func (s *Server) runSpecificRestaurantAnalysisBackground(ctx context.Context, userID, restaurantName, pushUserID string) {
	rest, err := ai.SearchSpecificRestaurantByName(ctx, s.GeminiClient, restaurantName)
	if err != nil || rest == nil || rest.Name == "" {
		_ = s.LineClient.PushText(ctx, pushUserID, fmt.Sprintf("⚠️ 找不到關於餐廳「%s」的評價資訊。", restaurantName), nil)
		return
	}

	subRes := s.BatchService.SubmitRestaurantBatchJob(
		ctx,
		userID,
		map[string]float64{"latitude": 0.0, "longitude": 0.0},
		[]ai.RestaurantDetail{*rest},
		s.resolveWebhookDomain(),
	)
	if subRes.Status != "success" {
		_ = s.LineClient.PushText(ctx, pushUserID, fmt.Sprintf("❌ %s", subRes.ErrorMessage), nil)
	}
}

func (s *Server) handleYouTubeSummaryPostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	mode, _ := data["mode"].(string)
	rawURL, _ := data["url"].(string)
	if mode == "" || rawURL == "" {
		return
	}

	modeText := "Twitter 分享文案"
	if mode == "detail" {
		modeText = "詳細摘要"
	}
	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, fmt.Sprintf("⏳ 正在生成%s，請稍候...", modeText), nil)

	res := s.Orchestrator.ContentAgent.SummarizeYouTube(ctx, rawURL, mode)
	var out string
	if res.Status != "success" {
		errMsg := res.ErrorMessage
		if errMsg == "" {
			errMsg = "無法生成影片摘要"
		}
		out = fmt.Sprintf("⚠️ %s", errMsg)
	} else {
		out = fmt.Sprintf("%s\n\n%s", rawURL, res.Summary)
	}
	if userID != "" {
		_ = s.LineClient.PushText(ctx, userID, out, nil)
	}
}

func (s *Server) handleImageAnalyzePostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	mode, _ := data["mode"].(string)
	s.mu.RLock()
	_, hasImg := s.imageTempStore[userID]
	s.mu.RUnlock()

	if userID == "" || !hasImg {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⚠️ 圖片已過期，請重新傳送圖片。", nil)
		return
	}

	if mode == "agentic_vision" {
		s.mu.Lock()
		s.pendingAgenticVision[userID] = true
		s.mu.Unlock()
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken,
			"🔍 Agentic Vision 模式\n\n請輸入你想要分析的指令，例如：\n• 數一數圖片中有幾個人\n• 找出圖片中所有的文字\n• 分析圖表中的數據趨勢",
			nil,
		)
		return
	}

	s.mu.Lock()
	imgData := s.imageTempStore[userID]
	delete(s.imageTempStore, userID)
	s.mu.Unlock()

	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⏳ 正在使用識別圖片分析中，請稍候...", nil)

	result := s.Orchestrator.ProcessImage(ctx, imgData, "")
	respText := agents.FormatOrchestratorResponse(result)
	if utf8.RuneCountInString(respText) > 4500 {
		runes := []rune(respText)
		respText = string(runes[:4400]) + "\n\n... (訊息過長，已截斷)"
	}
	_ = s.LineClient.PushText(ctx, userID, respText, nil)
}

func (s *Server) handleBookmarkSavePostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	docID, _ := data["id"].(string)
	if docID == "" || s.BookmarkService == nil || !s.BookmarkService.Available() {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🔖 書籤功能暫時無法使用，請稍後再試。", nil)
		return
	}

	doc := s.BookmarkService.ConfirmSave(userID, docID)
	if doc != nil {
		title, _ := doc["title"].(string)
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, fmt.Sprintf("✅ 已存入書籤：%s\n\n用 /list 查看所有書籤", title), nil)
	} else {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⚠️ 書籤候選已過期，請重新傳送網址。", nil)
	}
}

func (s *Server) handleBookmarkDeletePostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	docID, _ := data["id"].(string)
	if docID == "" || s.BookmarkService == nil || !s.BookmarkService.Available() {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🔖 書籤功能暫時無法使用，請稍後再試。", nil)
		return
	}

	if s.BookmarkService.Delete(userID, docID) {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🗑 已刪除書籤。", nil)
	} else {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⚠️ 找不到這個書籤（可能已刪除）。", nil)
	}
}

func (s *Server) handleResearchReportPostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	docID, _ := data["id"].(string)
	var doc map[string]any
	if docID != "" && s.BookmarkService != nil && s.BookmarkService.Available() {
		doc = s.BookmarkService.GetBookmark(userID, docID)
	}
	if doc == nil {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⚠️ 資料已過期，請重新傳送網址再試一次。", nil)
		return
	}

	baseURL := s.getAppBaseURL()
	cachedReportID, _ := doc["report_id"].(string)
	cachedAt, hasCachedAt := toFloat(doc["report_generated_at"])
	title, _ := doc["title"].(string)
	rawURL, _ := doc["url"].(string)

	if cachedReportID != "" && hasCachedAt && baseURL != "" &&
		float64(time.Now().Unix())-cachedAt < ReportCacheTTLSeconds {
		reportURL := fmt.Sprintf("%s/reports/%s", baseURL, cachedReportID)
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, fmt.Sprintf("📄 研究報告（先前已產生）：%s\n\n%s", title, reportURL), nil)
		return
	}

	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🔬 開始深入研究這篇文章（約 1-2 分鐘），完成後把報告連結傳給你。", nil)

	crawledText, err := s.Loader.LoadURL(ctx, rawURL, "normal")
	if err != nil {
		errMsg := line.FormatErrorMessage(err, "產生研究報告")
		_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("%s\n\n%s", rawURL, errMsg), nil)
		return
	}

	res, err := ai.GenerateResearchReport(ctx, s.GeminiClient, crawledText, rawURL)
	if err != nil {
		errMsg := line.FormatErrorMessage(err, "產生研究報告")
		_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("%s\n\n%s", rawURL, errMsg), nil)
		return
	}

	pageTitle := title
	if pageTitle == "" {
		pageTitle = "研究報告"
	}
	htmlPage := services.RenderReportPage(pageTitle, res.Markdown, rawURL, res.Sources)
	reportID := s.ReportStore.Put(htmlPage)
	s.BookmarkService.RecordReport(docID, reportID)

	if baseURL == "" {
		_ = s.LineClient.PushText(ctx, userID, "⚠️ 報告已產生但暫時無法提供連結，請稍後再試一次。", nil)
		return
	}

	reportURL := fmt.Sprintf("%s/reports/%s", baseURL, reportID)
	_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("📄 研究報告完成：%s\n\n%s", title, reportURL), nil)
}

func (s *Server) handleReadAloudPostback(ctx context.Context, event line.WebhookEvent, data map[string]any, userID string) {
	summaryID, _ := data["summary_id"].(string)
	if summaryID == "" {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "摘要已過期，請重新傳送網址。", nil)
		return
	}

	text, ok := s.getSummary(summaryID)
	if !ok {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "摘要已過期，請重新傳送網址。", nil)
		return
	}

	runes := []rune(text)
	if len(runes) > MaxTTSChars {
		text = string(runes[:MaxTTSChars])
	}

	baseURL := s.getAppBaseURL()
	if baseURL == "" {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "語音服務暫時無法使用，請稍後再試。", nil)
		return
	}

	m4aBytes, durationMs, err := s.GeminiClient.TextToSpeech(ctx, text)
	if err != nil {
		errText := line.FormatErrorMessage(err, "產生語音")
		_ = s.LineClient.PushText(ctx, userID, errText, nil)
		return
	}

	audioID := s.storeAudio(m4aBytes)
	audioURL := fmt.Sprintf("%s/audio/%s", baseURL, audioID)
	_ = s.LineClient.ReplyMessages(ctx, event.ReplyToken, []map[string]any{
		line.NewAudioMessage(audioURL, durationMs),
	})
}
