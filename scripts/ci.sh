#!/usr/bin/env bash
# Provider-neutral CI entry; install Go/Node and make deps before calling.
set -euo pipefail
source "$(dirname "$0")/common.sh"
python3 scripts/check.py
"$DSH_GO" vet -p "$DSH_GO_JOBS" ./...
bash scripts/test.sh unit
bash scripts/test.sh node
