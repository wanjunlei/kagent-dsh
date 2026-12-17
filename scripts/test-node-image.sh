#!/usr/bin/env bash
# Validate the complete Node suite against packaged runtime resources.
set -euo pipefail
source "$(dirname "$0")/common.sh"
mkdir -p "$DSH_BUILD_DIR/reports"
docker run --rm --init --workdir /opt/dsh \
 --mount "type=bind,source=$DSH_PROJECT_ROOT/tests,target=/opt/dsh/tests,readonly" \
 -e DSH_EMBEDDING_TEST_EXECUTABLE=/usr/local/bin/dsh-kagent \
 -e NO_PROXY=127.0.0.1,localhost --entrypoint node "${DSH_IMAGE:-dsh-kagent:dev}" \
 --test --test-reporter=tap '/opt/dsh/tests/node/*.test.mjs' \
 | tee "$DSH_BUILD_DIR/reports/node-image.tap"
