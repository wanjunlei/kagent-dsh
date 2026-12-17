#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/common.sh"
mkdir -p "$DSH_BUILD_DIR"
"$DSH_GO" build -p "$DSH_GO_JOBS" -trimpath -buildvcs=false -o "$DSH_BUILD_DIR/dsh-kagent" ./cmd/dsh-kagent
printf 'Adapter built: %s\n' "$DSH_BUILD_DIR/dsh-kagent"
