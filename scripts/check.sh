#!/usr/bin/env bash
set -euo pipefail

# KNOWN_FINDINGS:
# - staticcheck (step 4): 21 pre-existing ST1005 findings in internal/ai/{media,summarizer}.go
#   and internal/config/config.go are recorded in scripts/staticcheck.baseline.
#   Any NEW staticcheck finding fails this script.
# - govulncheck (step 5): 37 pre-existing vulnerabilities (Go 1.26.1 stdlib + 3 modules)
#   are recorded in scripts/govulncheck.baseline.
#   Any NEW govulncheck vulnerability ID fails this script.

REPO_ROOT=$(git rev-parse --show-toplevel)
cd "$REPO_ROOT"

sc_out=""
vuln_out=""
trap 'rm -f "$sc_out" "$vuln_out"' EXIT

echo "==> [1/6] gofmt"
unformatted=$(gofmt -l $(git ls-files '*.go'))
if [[ -n "$unformatted" ]]; then
  echo "Unformatted Go files found:"
  echo "$unformatted"
  echo "Run: gofmt -w $(echo "$unformatted" | tr '\n' ' ')"
  exit 1
fi

echo "==> [2/6] go build"
go build ./...

echo "==> [3/6] go vet"
go vet ./...

echo "==> [4/6] staticcheck"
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

echo "==> [5/6] govulncheck"
vuln_out=$(mktemp)
vuln_rc=0
go run golang.org/x/vuln/cmd/govulncheck@latest ./... >"$vuln_out" || vuln_rc=$?
if [[ "$vuln_rc" -ne 0 ]]; then
  found_vulns=$(grep -E '^Vulnerability #[0-9]+:' "$vuln_out" | sed -E 's/^Vulnerability #[0-9]+: //' | LC_ALL=C sort -u || true)
  if [[ -z "$found_vulns" ]]; then
    cat "$vuln_out"
    echo "govulncheck failed with exit code $vuln_rc"
    exit "$vuln_rc"
  fi
  new_vulns=$(comm -23 <(printf '%s\n' "$found_vulns") <(LC_ALL=C sort -u scripts/govulncheck.baseline))
  if [[ -n "$new_vulns" ]]; then
    echo "New govulncheck vulnerabilities (not in scripts/govulncheck.baseline):"
    echo "$new_vulns"
    cat "$vuln_out"
    exit 1
  fi
  echo "Note: $(printf '%s\n' "$found_vulns" | wc -l | tr -d ' ') pre-existing govulncheck findings match scripts/govulncheck.baseline (no new findings)."
fi

echo "==> [6/6] go test"
go test -race -count=1 -cover ./...
