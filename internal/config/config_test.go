package config

import (
	"testing"
)

func TestLoadFromEnv_MissingRequired(t *testing.T) {
	t.Setenv("ChannelSecret", "")
	t.Setenv("ChannelAccessToken", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("LINE_USER_ID", "")
	t.Setenv("ChannelAccessTokenHF", "")

	_, err := LoadFromEnv()
	if err == nil {
		t.Fatal("expected error when required env vars are missing")
	}
}

func TestLoadFromEnv_SuccessAndDefaults(t *testing.T) {
	t.Setenv("ChannelSecret", "sec")
	t.Setenv("ChannelAccessToken", "tok")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "proj")
	t.Setenv("LINE_USER_ID", "uid")
	t.Setenv("ChannelAccessTokenHF", "hftok")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("PORT", "")
	t.Setenv("ORCHESTRATOR_MODEL", "")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GoogleCloudLocation != "global" {
		t.Errorf("expected location=global, got %s", cfg.GoogleCloudLocation)
	}
	if cfg.Port != "8080" {
		t.Errorf("expected port=8080, got %s", cfg.Port)
	}
	if cfg.ChatModel != "gemini-3.1-flash-lite" {
		t.Errorf("expected ChatModel=gemini-3.1-flash-lite, got %s", cfg.ChatModel)
	}
	if cfg.OrchestratorModel != "gemini-4-hydrogen" {
		t.Errorf("expected OrchestratorModel=gemini-4-hydrogen, got %s", cfg.OrchestratorModel)
	}
	if cfg.SessionTimeoutMinutes != 30 {
		t.Errorf("expected SessionTimeoutMinutes=30, got %d", cfg.SessionTimeoutMinutes)
	}
	if !cfg.EnableGrounding || !cfg.EnableMapsGrounding {
		t.Errorf("expected grounding flags to default to true")
	}
	if cfg.VoiceAllowUnauthenticated {
		t.Errorf("expected VoiceAllowUnauthenticated to default to false")
	}
	if cfg.LineLoginChannelID != "" {
		t.Errorf("expected LineLoginChannelID to default to empty, got %q", cfg.LineLoginChannelID)
	}
}

func TestLoadFromEnv_VoiceAuthConfig(t *testing.T) {
	t.Setenv("ChannelSecret", "sec")
	t.Setenv("ChannelAccessToken", "tok")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "proj")
	t.Setenv("LINE_USER_ID", "uid")
	t.Setenv("ChannelAccessTokenHF", "hftok")
	t.Setenv("LINE_LOGIN_CHANNEL_ID", "2000123456")
	t.Setenv("VOICE_ALLOW_UNAUTHENTICATED", "true")
	t.Setenv("VOICE_ALLOWED_ORIGINS", "https://a.example.com, https://b.example.com , ")
	t.Setenv("APP_BASE_URL", "https://voice.example.com")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.LineLoginChannelID != "2000123456" {
		t.Errorf("expected LineLoginChannelID=2000123456, got %q", cfg.LineLoginChannelID)
	}
	if !cfg.VoiceAllowUnauthenticated {
		t.Errorf("expected VoiceAllowUnauthenticated=true")
	}
	if cfg.AppBaseURL != "https://voice.example.com" {
		t.Errorf("expected AppBaseURL=https://voice.example.com, got %q", cfg.AppBaseURL)
	}
	if len(cfg.VoiceAllowedOrigins) != 2 || cfg.VoiceAllowedOrigins[0] != "https://a.example.com" || cfg.VoiceAllowedOrigins[1] != "https://b.example.com" {
		t.Errorf("unexpected VoiceAllowedOrigins: %+v", cfg.VoiceAllowedOrigins)
	}
}
