package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const DefaultLineVerifyURL = "https://api.line.me/oauth2/v2.1/verify"

// VerifyLineIDToken verifies a LIFF ID token against LINE's OAuth2 verify endpoint
// and returns the verified subject ("sub") as the user ID.
func VerifyLineIDToken(ctx context.Context, httpClient *http.Client, verifyURL, idToken, channelID string) (string, error) {
	if channelID == "" {
		return "", errors.New("LINE Login channel ID is not configured")
	}
	if strings.TrimSpace(idToken) == "" {
		return "", errors.New("missing id_token")
	}
	if verifyURL == "" {
		verifyURL = DefaultLineVerifyURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}

	form := url.Values{}
	form.Set("id_token", idToken)
	form.Set("client_id", channelID)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, verifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("failed to build LINE verify request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("LINE verify request failed: %w", SanitizeError(err, idToken))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("LINE ID token rejected (status %d)", resp.StatusCode)
	}

	var body struct {
		Sub string `json:"sub"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", errors.New("failed to decode LINE verify response")
	}
	if strings.TrimSpace(body.Sub) == "" {
		return "", errors.New("LINE verify response missing sub")
	}
	return body.Sub, nil
}
