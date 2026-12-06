#!/bin/bash
# check.sh — local guardrail for the rodney fork (zero GitHub Actions minutes).
#   ./scripts/check.sh          fast: go vet + go build + go test -short (~5s, no browser)
#   ./scripts/check.sh --full   full: + go test with Chrome (~300s; a window opens)
# The pre-push hook runs the fast tier by default; --full / CHECK=1 on demand.
#
# -short is the tier that matters: 207 tests, zero Chrome (browser tests
# t.Skip via tb(t)). Until 2026-12-06 the fast tier ran only vet+build because
# `go test` opened a window — so five releases shipped without a single test
# run before push. -short closes that gap without stealing focus.
set -euo pipefail
cd "$(dirname "$0")/.."

echo "── go vet ──"
go vet ./...

echo "── go build ──"
go build -o /tmp/rodney-check-bin .
rm -f /tmp/rodney-check-bin
echo "  build ok"

echo "── go test -short (no browser) ──"
go test -short ./...

if [ "${1:-}" = "--full" ] || [ "${CHECK:-0}" = "1" ]; then
    echo "── go test (full) ──"
    go test ./...
fi

echo "✓ check ok"
