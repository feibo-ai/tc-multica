#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODE="${1:-corpus}"
INPUT="${2:-}"

cd "$ROOT/server"

case "$MODE" in
  corpus)
    CGO_ENABLED=0 go test ./internal/usageevidence -run 'TestCorpusRunsReducersAndServerAcknowledgedReplay|TestOutboxRemainsPendingUntilMatchingServerReceipt' -count=1
    CGO_ENABLED=0 go run ./cmd/usage_v2_evidence -mode corpus
    ;;
  canary)
    CGO_ENABLED=0 go test ./internal/usageevidence -run 'TestCanaryRequiresProvenanceDimensionsAndClosedCoverage' -count=1
    CGO_ENABLED=0 go run ./cmd/usage_v2_evidence -mode canary -input "$INPUT"
    ;;
  *)
    echo "usage: $0 [corpus|canary] [canary-input.json]" >&2
    exit 64
    ;;
esac
