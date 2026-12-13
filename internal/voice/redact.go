package voice

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var sensitiveQueryParamRe = regexp.MustCompile(`(?i)([?&](?:key|api_key|token|id_token|access_token)=)([^&\s"']+)`)

// RedactUserID returns a short stable hash representation of a user ID suitable for logs.
func RedactUserID(userID string) string {
	if userID == "" {
		return "<empty>"
	}
	sum := sha256.Sum256([]byte(userID))
	return "u:" + hex.EncodeToString(sum[:4])
}

// SanitizeURL redacts sensitive query parameters (such as ?key=...) from a URL string.
func SanitizeURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
			return rawURL[:idx] + "?REDACTED"
		}
		return rawURL
	}
	q := u.Query()
	changed := false
	for k := range q {
		switch strings.ToLower(k) {
		case "key", "api_key", "token", "id_token", "access_token":
			q.Set(k, "REDACTED")
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// SanitizeErrorString removes sensitive query parameter values and any explicit secrets from s.
func SanitizeErrorString(s string, secrets ...string) string {
	out := sensitiveQueryParamRe.ReplaceAllString(s, "${1}REDACTED")
	for _, sec := range secrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, "REDACTED")
		}
	}
	return out
}

// SanitizeError returns an error with sensitive query params and explicit secrets redacted.
func SanitizeError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	return errors.New(SanitizeErrorString(err.Error(), secrets...))
}

// SanitizeClientErrorField strips newlines and clips a client_error log field to maxRunes.
func SanitizeClientErrorField(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if maxRunes > 0 {
		runes := []rune(s)
		if len(runes) > maxRunes {
			s = string(runes[:maxRunes])
		}
	}
	return s
}
