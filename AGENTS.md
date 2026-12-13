# AGENTS.md

## Verification

Run `./scripts/check.sh` (same command as CI).

## Enforced Rules

| Rule | Enforced by |
| --- | --- |
| `gofmt` clean across all tracked `.go` files | `scripts/check.sh` step 1 |
| No bare `http.Client` for user URLs in `internal/loader` | `internal/loader/guard_test.go` |
| User-URL fetches go through `loader.ValidateURL` + `NewSafeHTTPClient` | `internal/loader/guard_test.go` + `internal/loader/ssrf_test.go` |
| Single writer goroutine per WebSocket in `internal/voice` and `internal/handlers/voice_ws.go` | `internal/voice/guard_test.go` |
| No Gemini API key or raw user IDs in voice or agents logs/errors | `internal/voice/session_test.go` (`TestNoAPIKeyInLogsOrErrors`) + `internal/agents/guard_test.go` |
| All tests pass with `-race` | `scripts/check.sh` step 6 |

## Repo Facts

- Go version: `1.26.12` (`go.mod`).
- Package layout: `internal/handlers`, `internal/agents`, `internal/loader`, `internal/services`, `internal/line`, `internal/gemini`, `internal/firestore` (plus `internal/ai`, `internal/config`, `internal/voice`).
- Secrets are loaded only via environment variables (`internal/config/config.go`).
- Never log secrets or API keys.
