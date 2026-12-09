package handlers

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kkdai/linebot-helper-go/internal/services"
)

type binaryEntry struct {
	Data      []byte
	CreatedAt time.Time
}

type textEntry struct {
	Text      string
	CreatedAt time.Time
}

type resumeEntry struct {
	Handle    string
	CreatedAt time.Time
}

func (s *Server) handleServeReport(w http.ResponseWriter, r *http.Request) {
	reportID := r.PathValue("report_id")
	if s.ReportStore != nil {
		if htmlStr, ok := s.ReportStore.Get(reportID); ok && htmlStr != "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(htmlStr))
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(services.RenderExpiredPage()))
}

func (s *Server) storeAnnotatedImage(data []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.annotatedImageStore {
		if now.Sub(v.CreatedAt) > AnnotatedImageTTL {
			delete(s.annotatedImageStore, k)
		}
	}
	id := uuid.NewString()
	s.annotatedImageStore[id] = binaryEntry{Data: data, CreatedAt: now}
	return id
}

func (s *Server) handleServeImage(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	s.mu.Lock()
	entry, ok := s.annotatedImageStore[imageID]
	if ok && time.Since(entry.CreatedAt) > AnnotatedImageTTL {
		delete(s.annotatedImageStore, imageID)
		ok = false
	}
	s.mu.Unlock()

	if !ok {
		http.Error(w, "Image not found or expired", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.Data)
}

func (s *Server) storeAudio(data []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.audioStore {
		if now.Sub(v.CreatedAt) > AudioTTL {
			delete(s.audioStore, k)
		}
	}
	id := uuid.NewString()
	s.audioStore[id] = binaryEntry{Data: data, CreatedAt: now}
	return id
}

func (s *Server) handleServeAudio(w http.ResponseWriter, r *http.Request) {
	audioID := r.PathValue("audio_id")
	s.mu.Lock()
	entry, ok := s.audioStore[audioID]
	if ok && time.Since(entry.CreatedAt) > AudioTTL {
		delete(s.audioStore, audioID)
		ok = false
	}
	s.mu.Unlock()

	if !ok {
		http.Error(w, "Audio not found or expired", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "audio/mp4")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.Data)
}

func (s *Server) storeSummary(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.summaryStore {
		if now.Sub(v.CreatedAt) > SummaryTTL {
			delete(s.summaryStore, k)
		}
	}
	id := uuid.NewString()
	s.summaryStore[id] = textEntry{Text: text, CreatedAt: now}
	return id
}

func (s *Server) getSummary(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.summaryStore[id]
	if !ok || time.Since(entry.CreatedAt) > SummaryTTL {
		delete(s.summaryStore, id)
		return "", false
	}
	return entry.Text, true
}

func (s *Server) handleServeLIFF(w http.ResponseWriter, r *http.Request) {
	indexPath := s.StaticDir + "/liff/index.html"
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		http.Error(w, "LIFF app not found", http.StatusNotFound)
		return
	}
	htmlStr := strings.ReplaceAll(string(raw), "{{LIFF_ID}}", s.Config.LiffID)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(htmlStr))
}
