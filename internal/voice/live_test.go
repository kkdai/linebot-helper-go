package voice

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestBuildLiveSetupMessageAndSystemInstruction(t *testing.T) {
	lat := 25.033
	lng := 121.565
	inst := BuildSystemInstruction(&lat, &lng)
	if !strings.Contains(inst, "25.033000") || !strings.Contains(inst, "121.565000") {
		t.Errorf("expected coordinates in instruction, got %s", inst)
	}

	instNoLoc := BuildSystemInstruction(nil, nil)
	if !strings.Contains(instNoLoc, "未提供位置") {
		t.Errorf("expected no-location notice, got %s", instNoLoc)
	}

	// PTT disables automatic VAD
	msgPTT := BuildLiveSetupMessage("", inst, false, BuildVoiceTools(), "h-123", "")
	setupPTT := msgPTT["setup"].(map[string]any)
	ricPTT := setupPTT["realtimeInputConfig"].(map[string]any)
	aadPTT := ricPTT["automaticActivityDetection"].(map[string]any)
	if aadPTT["disabled"] != true {
		t.Errorf("expected automaticActivityDetection.disabled=true in PTT mode")
	}
	resump := setupPTT["sessionResumption"].(map[string]any)
	if resump["handle"] != "h-123" {
		t.Errorf("expected handle=h-123, got %v", resump["handle"])
	}

	// Handsfree with low VAD sensitivity
	msgHF := BuildLiveSetupMessage("", inst, true, BuildVoiceTools(), "", "low")
	setupHF := msgHF["setup"].(map[string]any)
	ricHF := setupHF["realtimeInputConfig"].(map[string]any)
	aadHF := ricHF["automaticActivityDetection"].(map[string]any)
	if aadHF["startOfSpeechSensitivity"] != "START_SENSITIVITY_LOW" {
		t.Errorf("expected START_SENSITIVITY_LOW, got %v", aadHF)
	}
}

func TestBuildLiveSetupMessage_HandsfreeVADAndPTT(t *testing.T) {
	inst := BuildSystemInstruction(nil, nil)

	// 1. PTT: disabled=true and no other fields
	msgPTT := BuildLiveSetupMessage("", inst, false, nil, "", "")
	aadPTT := msgPTT["setup"].(map[string]any)["realtimeInputConfig"].(map[string]any)["automaticActivityDetection"].(map[string]any)
	if len(aadPTT) != 1 || aadPTT["disabled"] != true {
		t.Errorf("PTT automaticActivityDetection must be {disabled:true} only, got %+v", aadPTT)
	}

	// 2. Handsfree default: explicit HIGH/HIGH + 200ms prefix + 800ms silence
	msgHFDef := BuildLiveSetupMessage("", inst, true, nil, "", "")
	ricDef, ok := msgHFDef["setup"].(map[string]any)["realtimeInputConfig"].(map[string]any)
	if !ok {
		t.Fatalf("handsfree default must include realtimeInputConfig")
	}
	aadDef, ok := ricDef["automaticActivityDetection"].(map[string]any)
	if !ok {
		t.Fatalf("handsfree default must include automaticActivityDetection")
	}
	if len(aadDef) != 4 ||
		aadDef["startOfSpeechSensitivity"] != "START_SENSITIVITY_HIGH" ||
		aadDef["endOfSpeechSensitivity"] != "END_SENSITIVITY_HIGH" ||
		aadDef["prefixPaddingMs"] != 200 ||
		aadDef["silenceDurationMs"] != 800 {
		t.Errorf("unexpected handsfree default automaticActivityDetection: %+v", aadDef)
	}

	// 3. Handsfree low (noisy environment): LOW start, HIGH end, 300ms prefix, 800ms silence
	msgHFLow := BuildLiveSetupMessage("", inst, true, nil, "", "low")
	aadLow := msgHFLow["setup"].(map[string]any)["realtimeInputConfig"].(map[string]any)["automaticActivityDetection"].(map[string]any)
	if len(aadLow) != 4 ||
		aadLow["startOfSpeechSensitivity"] != "START_SENSITIVITY_LOW" ||
		aadLow["endOfSpeechSensitivity"] != "END_SENSITIVITY_HIGH" ||
		aadLow["prefixPaddingMs"] != 300 ||
		aadLow["silenceDurationMs"] != 800 {
		t.Errorf("unexpected handsfree low automaticActivityDetection: %+v", aadLow)
	}
}

func TestFormatSessionSummary(t *testing.T) {
	if s := FormatSessionSummary(nil); s != "" {
		t.Errorf("expected empty summary for nil turns, got %q", s)
	}
	turns := []Turn{
		{UserSpeech: "你好", AIResponse: "嗨，需要幫忙嗎"},
		{UserSpeech: "天氣如何", AIResponse: "晴天 30 度"},
	}
	s := FormatSessionSummary(turns)
	if !strings.HasPrefix(s, "🎤") || !strings.Contains(s, "你好") || !strings.Contains(s, "晴天 30 度") {
		t.Errorf("unexpected summary: %s", s)
	}

	var manyTurns []Turn
	for i := 0; i < 25; i++ {
		manyTurns = append(manyTurns, Turn{
			UserSpeech: strings.Repeat("問", 200),
			AIResponse: strings.Repeat("答", 200),
		})
	}
	longSummary := FormatSessionSummary(manyTurns)
	if len([]rune(longSummary)) > 4500 {
		t.Errorf("expected summary truncated to <=4500 runes, got %d", len([]rune(longSummary)))
	}
}

func TestMakeToolHandler(t *testing.T) {
	doneCh := make(chan string, 1)
	lat := 25.03
	lng := 121.56

	th := MakeToolHandler(&lat, &lng, nil, func(ctx context.Context, req string) {
		doneCh <- req
	}, func(ctx context.Context, lat, lng float64, placeType, customQuery string) map[string]any {
		return map[string]any{
			"status":     "success",
			"places":     "測試停車場",
			"place_type": placeType,
		}
	})

	ctx := context.Background()
	res := th(ctx, "delegate_to_assistant", map[string]any{"request": "幫我摘要這部影片"})
	if res["status"] != "accepted" {
		t.Fatalf("expected status=accepted, got %+v", res)
	}
	select {
	case got := <-doneCh:
		if got != "幫我摘要這部影片" {
			t.Errorf("unexpected delegated request: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for background delegate")
	}

	mapsRes := th(ctx, "search_nearby_places", map[string]any{"place_type": "parking"})
	if mapsRes["status"] != "success" || mapsRes["places"] != "測試停車場" {
		t.Errorf("unexpected maps tool result: %+v", mapsRes)
	}

	noLocHandler := MakeToolHandler(nil, nil, nil, nil, nil)
	noLocRes := noLocHandler(ctx, "search_nearby_places", map[string]any{})
	if noLocRes["status"] != "error" {
		t.Errorf("expected error when coordinates missing, got %+v", noLocRes)
	}
}
