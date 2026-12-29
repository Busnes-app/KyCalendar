#!/usr/bin/env bash
# Runs the suite end-to-end driver. Needs Docker with compose and buildx, Go and jq. On Major:
# kslot e2e/suite/run.sh, with E2E_BUILDER naming a memory-capped buildx builder.
set -euo pipefail
cd "$(dirname "$0")"
# -json without -v prints each scenario's result as it finishes, so a time-out still shows what passed.
go test -tags kye2e -count=1 -timeout 75m -json ./... | jq --unbuffered -rj '.Output // empty'
