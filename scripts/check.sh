#!/usr/bin/env bash
set -euo pipefail

# KNOWN_FINDINGS:
# - staticcheck (step 4): 21 pre-existing ST1005 findings in internal/ai/{media,summarizer}.go
#   and internal/config/config.go are recorded in scripts/staticcheck.baseline.
#   Any NEW staticcheck finding fails this script.

REPO_ROOT=$(git rev-parse --show-toplevel)
cd "$REPO_ROOT"

sc_out=""
trap 'rm -f "$sc_out"' EXIT

echo "==> [1/7] gofmt"
unformatted=$(gofmt -l $(git ls-files '*.go'))
if [[ -n "$unformatted" ]]; then
  echo "Unformatted Go files found:"
  echo "$unformatted"
  echo "Run: gofmt -w $(echo "$unformatted" | tr '\n' ' ')"
  exit 1
fi

echo "==> [2/7] go build"
go build ./...

echo "==> [3/7] go vet"
go vet ./...

echo "==> [4/7] staticcheck"
sc_out=$(mktemp)
sc_rc=0
go run honnef.co/go/tools/cmd/staticcheck@2025.1.1 ./... >"$sc_out" || sc_rc=$?
if [[ "$sc_rc" -ne 0 ]]; then
  if [[ ! -s "$sc_out" ]]; then
    echo "staticcheck failed with exit code $sc_rc"
    exit "$sc_rc"
  fi
  new_sc=$(comm -23 <(LC_ALL=C sort -u "$sc_out") <(LC_ALL=C sort -u scripts/staticcheck.baseline))
  if [[ -n "$new_sc" ]]; then
    echo "New staticcheck findings (not in scripts/staticcheck.baseline):"
    echo "$new_sc"
    exit 1
  fi
  echo "Note: $(wc -l < "$sc_out" | tr -d ' ') pre-existing staticcheck findings match scripts/staticcheck.baseline (no new findings)."
fi

echo "==> [5/7] govulncheck"
go run golang.org/x/vuln/cmd/govulncheck@latest ./...

echo "==> [6/7] go test"
go test -race -count=1 -cover ./...

echo "==> [7/7] liff js tests"
if command -v node >/dev/null 2>&1; then
  node --test static/liff/*.test.js
else
  echo "Note: skipping LIFF JS tests (node not found in PATH)."
fi
