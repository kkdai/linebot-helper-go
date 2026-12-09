package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kkdai/linebot-helper-go/internal/agents"
	"github.com/kkdai/linebot-helper-go/internal/ai"
	"github.com/kkdai/linebot-helper-go/internal/line"
	"github.com/kkdai/linebot-helper-go/internal/loader"
)

var specificRestaurantDishRegex = regexp.MustCompile(`幫我查一下\s*(.*?)\s*(?:的)?菜色`)

func (s *Server) handleMessageEvent(ctx context.Context, event line.WebhookEvent) {
	if event.Message == nil {
		return
	}
	switch event.Source.Type {
	case "group":
		slog.Info("Group message ignored", "group_id", event.Source.GroupID)
		return
	case "room":
		slog.Info("Room message ignored", "room_id", event.Source.RoomID)
		return
	}

	userID := event.Source.UserID
	if userID == "" {
		return
	}

	switch event.Message.Type {
	case "text":
		msgText := event.Message.Text

		s.mu.RLock()
		pending := s.pendingAgenticVision[userID]
		s.mu.RUnlock()
		if pending {
			s.handleAgenticVisionWithPrompt(ctx, event, userID, msgText)
			return
		}

		if cmd, arg, ok := line.ParseBookmarkCommand(msgText); ok {
			s.handleBookmarkCommand(ctx, event, userID, cmd, arg)
			return
		}

		urls, mode := loader.ExtractURLAndMode(msgText)
		if len(urls) > 0 {
			s.handleURLMessage(ctx, event, userID, urls, mode)
		} else {
			s.handleTextMessageViaOrchestrator(ctx, event, userID, msgText, "", "", false)
		}

	case "image":
		s.handleImageMessage(ctx, event, userID)

	case "audio":
		s.handleAudioMessage(ctx, event, userID)

	case "location":
		s.handleLocationMessage(ctx, event, userID)
	}
}

func (s *Server) handleURLMessage(ctx context.Context, event line.WebhookEvent, userID string, urls []string, mode string) {
	var results []map[string]any

	for _, rawURL := range urls {
		slog.Info("Crawling URL", "url", rawURL)
		crawledText, err := s.Loader.LoadURL(ctx, rawURL, "normal")
		if err != nil {
			errMsg := line.FormatErrorMessage(err, "處理網址")
			results = append(results, line.NewTextMessage(fmt.Sprintf("%s\n\n%s", rawURL, errMsg), nil))
			continue
		}
		if strings.TrimSpace(crawledText) == "" {
			results = append(results, line.NewTextMessage(fmt.Sprintf("⚠️ 無法從此網址擷取內容：\n%s", rawURL), nil))
			continue
		}

		posts := ai.GenerateSocialMediaPosts(ctx, s.GeminiClient, crawledText)
		var bookmarkDocID string
		if s.BookmarkService != nil && s.BookmarkService.Available() && posts.SummaryAnalysis != "" {
			bookmarkDocID = s.BookmarkService.SaveCandidate(userID, rawURL, posts.Title, posts.SummaryAnalysis)
		}

		fbText := fmt.Sprintf("%s\n\n🔗 原文連結： %s", posts.Facebook, rawURL)
		liText := fmt.Sprintf("%s\n\n🔗 原文連結： %s", posts.LinkedIn, rawURL)
		thText := fmt.Sprintf("%s\n\n🔗 原文連結： %s", posts.Threads, rawURL)

		carousel := line.BuildSocialCarousel(posts.Title, posts.SummaryAnalysis, rawURL, bookmarkDocID, fbText, liText, thText)
		results = append(results, line.NewFlexMessage("📝 社群爆款文案摘要", carousel, nil))
		results = append(results,
			line.NewTextMessage(fmt.Sprintf("📘 Facebook 爆款文案：\n--------------------\n%s", fbText), nil),
			line.NewTextMessage(fmt.Sprintf("💼 LinkedIn 專業貼文：\n--------------------\n%s", liText), nil),
			line.NewTextMessage(fmt.Sprintf("💬 Threads 脆友討論：\n--------------------\n%s", thText), nil),
		)
	}

	if len(results) > 0 {
		if len(results) > 5 {
			results = results[:5]
		}
		_ = s.LineClient.ReplyMessages(ctx, event.ReplyToken, results)
	}
}

func (s *Server) handleTextMessageViaOrchestrator(
	ctx context.Context,
	event line.WebhookEvent,
	userID string,
	text string,
	pushUserID string,
	replyPrefix string,
	offerTTS bool,
) {
	msg := strings.TrimSpace(text)

	if m := specificRestaurantDishRegex.FindStringSubmatch(msg); len(m) > 1 {
		restaurantName := strings.TrimSpace(m[1])
		targetUID := pushUserID
		if targetUID == "" {
			targetUID = userID
		}
		ackText := fmt.Sprintf("🔍 收到！正在為您對「%s」進行深度評論與招牌菜色大數據分析，大約需要 1-2 分鐘，請稍候...", restaurantName)
		if event.ReplyToken != "" && pushUserID == "" {
			_ = s.LineClient.ReplyText(ctx, event.ReplyToken, ackText, nil)
		} else {
			_ = s.LineClient.PushText(ctx, targetUID, ackText, nil)
		}
		go s.runSpecificRestaurantAnalysisBackground(context.Background(), userID, restaurantName, targetUID)
		return
	}

	result := s.Orchestrator.ProcessText(ctx, userID, msg, "normal")
	answerText := agents.FormatOrchestratorResponse(result)
	responseText := replyPrefix + answerText

	if utf8.RuneCountInString(responseText) > 4500 {
		runes := []rune(responseText)
		responseText = string(runes[:4400]) + "\n\n... (訊息過長，已截斷)"
	}

	var qrItems []line.QuickReplyItem
	for _, resp := range result.Responses {
		if resp.Intent == "restaurant_search" && resp.HasLocation && resp.Status == "success" {
			dataBytes, _ := json.Marshal(map[string]any{
				"action":    "foodie_deep_analysis",
				"latitude":  resp.Latitude,
				"longitude": resp.Longitude,
			})
			qrItems = append(qrItems, line.NewPostbackButton(
				"🔍 深度評論分析 (Batch)",
				string(dataBytes),
				"🔍 進行深度評論與招牌菜色分析",
			))
			break
		}
	}

	if offerTTS && strings.TrimSpace(answerText) != "" {
		summaryID := s.storeSummary(answerText)
		dataBytes, _ := json.Marshal(map[string]string{
			"action":     "read_aloud",
			"summary_id": summaryID,
		})
		qrItems = append(qrItems, line.NewPostbackButton(
			"🔊 用語音聽",
			string(dataBytes),
			"🔊 用語音聽回覆",
		))
	}

	var qr *line.QuickReply
	if len(qrItems) > 0 {
		qr = line.NewQuickReply(qrItems...)
	}

	if pushUserID != "" {
		_ = s.LineClient.PushText(ctx, pushUserID, responseText, qr)
	} else {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, responseText, qr)
	}
}

func (s *Server) handleImageMessage(ctx context.Context, event line.WebhookEvent, userID string) {
	imgBytes, err := s.LineClient.GetMessageContent(ctx, event.Message.ID)
	if err != nil {
		errMsg := line.FormatErrorMessage(err, "處理圖片")
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, errMsg, nil)
		return
	}

	s.mu.Lock()
	s.imageTempStore[userID] = imgBytes
	s.mu.Unlock()

	recData, _ := json.Marshal(map[string]string{"action": "image_analyze", "mode": "recognize"})
	agData, _ := json.Marshal(map[string]string{"action": "image_analyze", "mode": "agentic_vision"})
	qr := line.NewQuickReply(
		line.NewPostbackButton("識別圖片", string(recData), "識別圖片"),
		line.NewPostbackButton("Agentic Vision", string(agData), "Agentic Vision"),
	)
	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "📷 已收到圖片，請選擇分析方式：", qr)
}

func (s *Server) handleAgenticVisionWithPrompt(ctx context.Context, event line.WebhookEvent, userID, promptText string) {
	s.mu.Lock()
	delete(s.pendingAgenticVision, userID)
	imgData, ok := s.imageTempStore[userID]
	delete(s.imageTempStore, userID)
	s.mu.Unlock()

	if !ok || len(imgData) == 0 {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "⚠️ 圖片已過期，請重新傳送圖片。", nil)
		return
	}

	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, fmt.Sprintf("⏳ 正在使用 Agentic Vision 分析中，請稍候...\n\n📝 指令：%s", promptText), nil)

	result := s.Orchestrator.ProcessImageAgentic(ctx, imgData, promptText)
	respText := agents.FormatOrchestratorResponse(result)
	if utf8.RuneCountInString(respText) > 4500 {
		runes := []rune(respText)
		respText = string(runes[:4400]) + "\n\n... (訊息過長，已截斷)"
	}

	messages := []map[string]any{line.NewTextMessage(respText, nil)}
	baseURL := s.getAppBaseURL()
	if baseURL != "" {
		for _, r := range result.Responses {
			for _, imgBytes := range r.Images {
				imgID := s.storeAnnotatedImage(imgBytes)
				imgURL := fmt.Sprintf("%s/images/%s", baseURL, imgID)
				messages = append(messages, line.NewImageMessage(imgURL, imgURL))
			}
		}
	}
	_ = s.LineClient.PushMessages(ctx, userID, messages)
}

func (s *Server) handleAudioMessage(ctx context.Context, event line.WebhookEvent, userID string) {
	s.LineClient.ShowLoadingAnimation(ctx, userID, 60)

	audioBytes, err := s.LineClient.GetMessageContent(ctx, event.Message.ID)
	if err != nil {
		errText := line.FormatErrorMessage(err, "處理語音訊息")
		if rErr := s.LineClient.ReplyText(ctx, event.ReplyToken, errText, nil); rErr != nil {
			_ = s.LineClient.PushText(ctx, userID, errText, nil)
		}
		return
	}

	transcription, err := ai.TranscribeAudio(ctx, s.GeminiClient, audioBytes, "audio/mp4")
	if err != nil {
		errText := line.FormatErrorMessage(err, "處理語音訊息")
		if rErr := s.LineClient.ReplyText(ctx, event.ReplyToken, errText, nil); rErr != nil {
			_ = s.LineClient.PushText(ctx, userID, errText, nil)
		}
		return
	}

	t := strings.TrimSpace(transcription)
	if t == "" {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "無法辨識語音內容，請重新錄製。", nil)
		return
	}

	s.handleTextMessageViaOrchestrator(
		ctx,
		event,
		userID,
		t,
		"",
		fmt.Sprintf("🎤 你說的是：%s\n\n", t),
		true,
	)
}

func (s *Server) handleLocationMessage(ctx context.Context, event line.WebhookEvent, userID string) {
	lat := event.Message.Latitude
	lng := event.Message.Longitude
	addr := event.Message.Address

	makeBtn := func(label, placeType string) line.QuickReplyItem {
		b, _ := json.Marshal(map[string]any{
			"action":     "search_nearby",
			"place_type": placeType,
			"latitude":   lat,
			"longitude":  lng,
			"address":    addr,
		})
		return line.NewPostbackButton(label, string(b), label)
	}

	qr := line.NewQuickReply(
		makeBtn("⛽ 找加油站", "gas_station"),
		makeBtn("🅿️ 找停車場", "parking"),
		makeBtn("🍴 找餐廳", "restaurant"),
	)

	if userID != "" && s.SessionManager != nil {
		s.SessionManager.GetOrCreateSession(userID)
		s.SessionManager.SetMetadata(userID, "last_location", map[string]any{
			"latitude":  lat,
			"longitude": lng,
			"address":   addr,
		})
	}

	displayAddr := addr
	if displayAddr == "" {
		displayAddr = "位置已記錄"
	}
	replyText := fmt.Sprintf("📍 已收到你的位置\n\n%s\n\n請選擇要搜尋的類型：", displayAddr)
	_ = s.LineClient.ReplyText(ctx, event.ReplyToken, replyText, qr)
}

func (s *Server) handleBookmarkCommand(ctx context.Context, event line.WebhookEvent, userID, command, argument string) {
	if s.BookmarkService == nil || !s.BookmarkService.Available() {
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🔖 書籤功能暫時無法使用，請稍後再試。", nil)
		return
	}

	switch command {
	case "save":
		rawURL := strings.TrimSpace(argument)
		if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
			_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "用法：/save <網址>\n例如：/save https://example.com", nil)
			return
		}
		_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "🔖 收到！正在擷取內容與產生摘要，完成後通知你。", nil)

		crawledText, err := s.Loader.LoadURL(ctx, rawURL, "normal")
		if err != nil {
			errMsg := line.FormatErrorMessage(err, "儲存書籤")
			_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("%s\n\n%s", rawURL, errMsg), nil)
			return
		}
		bs := ai.SummarizeForBookmark(ctx, s.GeminiClient, crawledText)
		s.BookmarkService.SaveDirect(userID, rawURL, bs.Title, bs.Summary)
		_ = s.LineClient.PushText(ctx, userID, fmt.Sprintf("✅ 已存入書籤：%s\n\n%s\n\n用 /list 查看所有書籤", bs.Title, bs.Summary), nil)

	case "list":
		bookmarks := s.BookmarkService.ListSaved(userID, 10)
		if len(bookmarks) == 0 {
			_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "📭 還沒有任何書籤。\n傳網址後按「🔖 儲存書籤」，或用 /save <網址> 新增。", nil)
			return
		}
		carousel := line.BuildBookmarkCarousel(bookmarks)
		_ = s.LineClient.ReplyMessages(ctx, event.ReplyToken, []map[string]any{
			line.NewFlexMessage("🔖 我的書籤", carousel, nil),
		})

	case "search":
		kw := strings.TrimSpace(argument)
		if kw == "" {
			_ = s.LineClient.ReplyText(ctx, event.ReplyToken, "用法：/search <關鍵字>\n例如：/search python", nil)
			return
		}
		results := s.BookmarkService.Search(userID, kw, 10)
		if len(results) == 0 {
			_ = s.LineClient.ReplyText(ctx, event.ReplyToken, fmt.Sprintf("🔍 找不到包含「%s」的書籤。", kw), nil)
			return
		}
		carousel := line.BuildBookmarkCarousel(results)
		_ = s.LineClient.ReplyMessages(ctx, event.ReplyToken, []map[string]any{
			line.NewFlexMessage(fmt.Sprintf("🔍 搜尋：%s", kw), carousel, nil),
		})
	}
}
