package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultLineVerifyURL = "https://api.line.me/oauth2/v2.1/verify"

	AuthReasonExpired = "expired"
	AuthReasonInvalid = "invalid"
)

// AuthError classifies an ID token verification failure without leaking token material.
type AuthError struct {
	Reason string // AuthReasonExpired ("expired") or AuthReasonInvalid ("invalid")
	Msg    string
}

func (e *AuthError) Error() string {
	return e.Msg
}

// AuthFailureReason returns the classified reason ("expired" or "invalid") for an auth error.
func AuthFailureReason(err error) string {
	var ae *AuthError
	if errors.As(err, &ae) && ae.Reason != "" {
		return ae.Reason
	}
	return AuthReasonInvalid
}

// VerifyLineIDToken verifies a LIFF ID token against LINE's OAuth2 verify endpoint
// and returns the verified subject ("sub") as the user ID.
func VerifyLineIDToken(ctx context.Context, httpClient *http.Client, verifyURL, idToken, channelID string) (string, error) {
	if channelID == "" {
		return "", &AuthError{Reason: AuthReasonInvalid, Msg: "LINE Login channel ID is not configured"}
	}
	if strings.TrimSpace(idToken) == "" {
		return "", &AuthError{Reason: AuthReasonInvalid, Msg: "missing id_token"}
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
		return "", &AuthError{Reason: AuthReasonInvalid, Msg: "failed to build LINE verify request"}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", &AuthError{
			Reason: AuthReasonInvalid,
			Msg:    fmt.Sprintf("LINE verify request failed: %v", SanitizeError(err, idToken)),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		reason := AuthReasonInvalid
		var errBody struct {
			ErrorDescription string `json:"error_description"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&errBody) == nil {
			if strings.Contains(strings.ToLower(errBody.ErrorDescription), "expired") {
				reason = AuthReasonExpired
			}
		}
		return "", &AuthError{
			Reason: reason,
			Msg:    fmt.Sprintf("LINE ID token rejected (status %d)", resp.StatusCode),
		}
	}

	var body struct {
		Sub string `json:"sub"`
		Aud string `json:"aud"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", &AuthError{Reason: AuthReasonInvalid, Msg: "failed to decode LINE verify response"}
	}
	if body.Aud != "" && body.Aud != channelID {
		return "", &AuthError{Reason: AuthReasonInvalid, Msg: "LINE ID token audience mismatch"}
	}
	if strings.TrimSpace(body.Sub) == "" {
		return "", &AuthError{Reason: AuthReasonInvalid, Msg: "LINE verify response missing sub"}
	}
	return body.Sub, nil
}
