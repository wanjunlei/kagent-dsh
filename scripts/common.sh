#!/usr/bin/env bash
# Shared by local development commands; no cluster/SSH setup is performed here.
set -euo pipefail
DSH_PROJECT_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
DSH_GO=${DSH_GO:-go}
DSH_GO_JOBS=${DSH_GO_JOBS:-2}
DSH_BUILD_DIR=${DSH_BUILD_DIR:-$DSH_PROJECT_ROOT/.build}
[[ "$DSH_BUILD_DIR" = /* ]] || DSH_BUILD_DIR="$DSH_PROJECT_ROOT/$DSH_BUILD_DIR"
export CGO_ENABLED=0
cd "$DSH_PROJECT_ROOT"
command -v "$DSH_GO" >/dev/null || { echo 'Go 1.27.3 is required (set DSH_GO to its executable)' >&2; exit 1; }
