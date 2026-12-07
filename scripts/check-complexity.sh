#!/usr/bin/env bash
# Opt-in local complexity check: fails when a Go function this branch touches
# exceeds the gocyclo limit in .golangci.yml (the hosted lint's limit).
# Not part of the push gate. Usage: scripts/check-complexity.sh [base-ref]
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec go run ./scripts/complexity -base "${1:-origin/main}"
