#!/usr/bin/env bash
# Current official HITL contract against the actual packaged DSH runtime.
set -euo pipefail
source "$(dirname "$0")/common.sh"
image=${DSH_IMAGE:-dsh-kagent:dev}
mkdir -p "$DSH_BUILD_DIR/reports"
"$DSH_GO" test -p "$DSH_GO_JOBS" -buildvcs=false -c -o "$DSH_BUILD_DIR/contract-image-tests" ./internal/adapter
docker run --rm --init --workdir /opt/dsh/internal/adapter \
 --mount "type=bind,source=$DSH_BUILD_DIR/contract-image-tests,target=/tmp/adapter-tests,readonly" \
 --mount "type=bind,source=$DSH_PROJECT_ROOT/internal/adapter/testdata,target=/opt/dsh/internal/adapter/testdata,readonly" \
 -e DSH_REAL_EXECUTABLE=/opt/dsh/node_modules/.bin/dsh \
 -e DSH_EMBEDDING_TEST_EXECUTABLE=/usr/local/bin/dsh-kagent \
 -e NO_PROXY=127.0.0.1,localhost --entrypoint /tmp/adapter-tests "$image" \
 -test.v -test.run '^(TestA2AQuestionContract|TestRealDSHA2AQuestionContract)$' -test.timeout=180s \
 | tee "$DSH_BUILD_DIR/reports/contract-image.txt"
