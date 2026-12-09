package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kkdai/linebot-helper-go/internal/line"
	"github.com/kkdai/linebot-helper-go/internal/services"
)

func (s *Server) handleGeminiStaticWebhook(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	bodyStr := string(bodyBytes)

	if s.Config.WebhookSigningSecret != "" {
		if !services.VerifyStaticWebhook(bodyStr, r.Header, s.Config.WebhookSigningSecret) {
			http.Error(w, `{"detail":"Invalid signature"}`, http.StatusBadRequest)
			return
		}
	}

	var payload map[string]any
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		http.Error(w, `{"detail":"Bad Request"}`, http.StatusBadRequest)
		return
	}

	s.dispatchBatchWebhookPayload(payload)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "received"})
}

func (s *Server) handleGeminiDynamicWebhook(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	token := r.Header.Get("Webhook-Signature")
	if token == "" {
		http.Error(w, `{"detail":"Missing signature header"}`, http.StatusBadRequest)
		return
	}

	claims, err := services.VerifyDynamicWebhook(r.Context(), token, s.JWKSURI, nil)
	if err != nil {
		http.Error(w, `{"detail":"Invalid JWT signature"}`, http.StatusBadRequest)
		return
	}

	s.dispatchBatchWebhookPayload(claims)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "received"})
}

func (s *Server) dispatchBatchWebhookPayload(payload map[string]any) {
	eventType, _ := payload["type"].(string)
	eventData, _ := payload["data"].(map[string]any)
	if eventData == nil {
		eventData = map[string]any{}
	}

	batchID, _ := eventData["id"].(string)
	if batchID == "" {
		batchID, _ = eventData["name"].(string)
	}

	switch eventType {
	case "batch.succeeded":
		outputFileURI, _ := eventData["output_file_uri"].(string)
		var userID string
		if um, ok := eventData["user_metadata"].(map[string]any); ok {
			userID, _ = um["user_id"].(string)
		}
		if userID == "" {
			if um, ok := payload["user_metadata"].(map[string]any); ok {
				userID, _ = um["user_id"].(string)
			}
		}
		if batchID != "" && outputFileURI != "" {
			go s.ProcessBatchCompletedWebhook(context.Background(), batchID, outputFileURI, userID)
		}
	case "batch.failed":
		if batchID != "" {
			go s.ProcessBatchFailedWebhook(context.Background(), batchID)
		}
	}
}

// ProcessBatchCompletedWebhook downloads batch results and pushes them to the user on LINE.
func (s *Server) ProcessBatchCompletedWebhook(ctx context.Context, batchJobID, outputFileURI, userID string) bool {
	if s.BatchService == nil {
		return false
	}
	if userID == "" {
		if m := s.BatchService.GetJobMapping(batchJobID); m != nil {
			userID, _ = m["user_id"].(string)
		}
	}
	if userID == "" {
		if info, err := s.BatchService.GetBatchJob(ctx, batchJobID); err == nil && info != nil {
			if strings.HasPrefix(info.DisplayName, "FoodieAnalysis_") {
				parts := strings.Split(info.DisplayName, "_")
				if len(parts) >= 2 {
					userID = parts[1]
				}
			}
		}
	}
	if userID == "" {
		slog.Error("Cannot process batch: no user_id associated", "batch_job_id", batchJobID)
		return true
	}

	items := s.BatchService.DownloadAndParseBatchResults(ctx, outputFileURI)
	if len(items) == 0 {
		_ = s.LineClient.PushText(ctx, userID, "⚠️ 深度美食評論分析處理完成，但無法解析分析結果。", nil)
		return true
	}

	messages := []map[string]any{
		line.NewTextMessage("🎉 **您的附近餐廳深度評論與菜色大數據分析已出爐！** 👇", nil),
	}
	for _, item := range items {
		messages = append(messages, line.NewTextMessage(fmt.Sprintf("🍴 **%s**\n\n%s", item.Name, item.Analysis), nil))
	}
	if err := s.LineClient.PushMessages(ctx, userID, messages); err != nil {
		slog.Error("Failed to push batch results", "error", err)
		return false
	}
	return true
}

// ProcessBatchFailedWebhook notifies the user when a batch job fails.
func (s *Server) ProcessBatchFailedWebhook(ctx context.Context, batchJobID string) bool {
	if s.BatchService == nil {
		return false
	}
	if m := s.BatchService.GetJobMapping(batchJobID); m != nil {
		if userID, _ := m["user_id"].(string); userID != "" {
			_ = s.LineClient.PushText(ctx, userID, "❌ 很抱歉，您的美食深度評論分析任務執行失敗，請稍後重試。", nil)
		}
	}
	return true
}

// StartBatchPollingLoop polls Gemini Batch API every 60 seconds for completed/failed FoodieAnalysis jobs.
func (s *Server) StartBatchPollingLoop(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.pollBatchJobsOnce(ctx)
			}
		}
	}()
}

func (s *Server) pollBatchJobsOnce(ctx context.Context) {
	if s.BatchService == nil || s.BatchService.APIKey == "" {
		return
	}
	jobs, err := s.BatchService.ListBatchJobs(ctx)
	if err != nil {
		return
	}
	for _, job := range jobs {
		if !strings.HasPrefix(job.DisplayName, "FoodieAnalysis_") {
			continue
		}
		parts := strings.Split(job.DisplayName, "_")
		if len(parts) < 3 {
			continue
		}
		userID := parts[1]
		isSucceeded := strings.Contains(job.State, "JOB_STATE_SUCCEEDED")
		isFailed := strings.Contains(job.State, "JOB_STATE_FAILED")

		if isSucceeded {
			destFile := job.DestFile
			if destFile == "" {
				slashParts := strings.Split(job.Name, "/")
				destFile = "files/batch-" + slashParts[len(slashParts)-1]
			}
			if s.ProcessBatchCompletedWebhook(ctx, job.Name, destFile, userID) {
				_ = s.BatchService.DeleteBatchJob(ctx, job.Name)
			}
		} else if isFailed {
			if s.ProcessBatchFailedWebhook(ctx, job.Name) {
				_ = s.BatchService.DeleteBatchJob(ctx, job.Name)
			}
		}
	}
}
