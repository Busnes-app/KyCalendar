#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
go build -tags kyhosted -o .browser/hostedassets ./e2e/hostedassets
