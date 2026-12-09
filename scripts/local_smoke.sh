#!/usr/bin/env bash
# Local smoke test: boots the server with fake credentials on :18080 and checks
# health, webhook signature handling, and that fake secrets never reach the logs.
set -u
cd "$(dirname "$0")/.."

PORT=18080
SECRET="fake-channel-secret-SMOKE-0123456789"
TOKEN="fake-access-token-SMOKE-abcdef"
TOKEN_HF="fake-hf-token-SMOKE-ghijkl"
BASE="http://127.0.0.1:${PORT}"
WORK="$(mktemp -d)"
LOG="$WORK/server.log"
BIN="$WORK/linebot-smoke"
PID=""
FAIL=0

cleanup() {
  if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
    kill "$PID" 2>/dev/null
    for _ in 1 2 3 4 5 6 7 8 9 10; do kill -0 "$PID" 2>/dev/null || break; sleep 0.3; done
    kill -9 "$PID" 2>/dev/null
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT INT TERM

pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*"; FAIL=1; }

if lsof -iTCP:${PORT} -sTCP:LISTEN >/dev/null 2>&1; then
  echo "port ${PORT} already in use"; exit 2
fi

echo "==> building"
go build -o "$BIN" . || { echo "build failed"; exit 2; }

echo "==> starting server on :${PORT}"
ChannelSecret="$SECRET" ChannelAccessToken="$TOKEN" ChannelAccessTokenHF="$TOKEN_HF" \
GOOGLE_CLOUD_PROJECT="fake-project" LINE_USER_ID="Ufakeuserid000000000000000000000" \
GOOGLE_AI_API_KEY="fake-ai-key-SMOKE-xyz" firecrawl_key="fake-firecrawl-SMOKE-key" \
PORT="$PORT" "$BIN" >"$LOG" 2>&1 &
PID=$!

up=0
for _ in $(seq 1 50); do
  kill -0 "$PID" 2>/dev/null || { echo "server exited early:"; cat "$LOG"; exit 2; }
  if curl -s -o /dev/null "$BASE/"; then up=1; break; fi
  sleep 0.2
done
[ "$up" = 1 ] || { echo "server did not come up"; cat "$LOG"; exit 2; }

# (a) health
code=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/")
[ "$code" = 200 ] && pass "(a) GET / health = 200" || fail "(a) GET / health = $code"

# (b) unsigned webhook -> 4xx, server still alive
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -d '{"events":[]}' "$BASE/")
case "$code" in 4??) pass "(b) unsigned POST = $code" ;; *) fail "(b) unsigned POST = $code (want 4xx)" ;; esac
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'X-Line-Signature: bogus' -d '{"events":[]}' "$BASE/")
case "$code" in 4??) pass "(b) bad-signature POST = $code" ;; *) fail "(b) bad-signature POST = $code (want 4xx)" ;; esac
kill -0 "$PID" 2>/dev/null && pass "(b) server alive after bad requests" || fail "(b) server died"
grep -qi 'panic' "$LOG" && fail "(b) panic in log" || pass "(b) no panic in log"

# (c) correctly signed empty-events webhook -> 200
BODY='{"destination":"Ufake","events":[]}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" -binary | base64)
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' \
  -H "X-Line-Signature: $SIG" -d "$BODY" "$BASE/")
[ "$code" = 200 ] && pass "(c) signed empty-events POST = 200" || fail "(c) signed POST = $code"

# (d) logs must not contain fake secrets
sleep 0.3
leak=0
for s in "$SECRET" "$TOKEN" "$TOKEN_HF" "fake-ai-key-SMOKE-xyz" "fake-firecrawl-SMOKE-key"; do
  if grep -qF -- "$s" "$LOG"; then fail "(d) secret leaked in log: ${s:0:12}..."; leak=1; fi
done
[ "$leak" = 0 ] && pass "(d) no fake secret in logs"

if [ "$FAIL" = 0 ]; then echo "SMOKE OK"; else echo "SMOKE FAILED"; echo "--- server log ---"; cat "$LOG"; fi
exit "$FAIL"
