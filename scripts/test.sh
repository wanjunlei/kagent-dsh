#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/common.sh"
mode=${1:-unit}
mkdir -p "$DSH_BUILD_DIR/reports"
case "$mode" in
 unit)
  # Explicitly select unit contracts; this is not the full native release gate.
  DSH_REAL_EXECUTABLE= DSH_EMBEDDING_TEST_EXECUTABLE= DSH_ARTIFACT_INTEGRATION= \
    "$DSH_GO" test -p "$DSH_GO_JOBS" -count=1 -json \
    -skip '^(TestRealDSH|TestArtifactSourceIntegration)' ./internal/... \
    | tee "$DSH_BUILD_DIR/reports/unit.jsonl"
  ;;
 node)
  test -d node_modules || { echo 'Run make deps first' >&2; exit 1; }
  bash scripts/build.sh
  DSH_EMBEDDING_TEST_EXECUTABLE="$DSH_BUILD_DIR/dsh-kagent" \
    NO_PROXY=127.0.0.1,localhost node --test --test-reporter=tap tests/node/*.test.mjs \
    | tee "$DSH_BUILD_DIR/reports/node.tap"
  ;;
 native)
  test -x node_modules/.bin/dsh || { echo 'Run make deps first' >&2; exit 1; }
  command -v bwrap >/dev/null || { echo 'Install a working bubblewrap sandbox before native integration' >&2; exit 1; }
  bash scripts/build.sh
  "$DSH_GO" test -p "$DSH_GO_JOBS" -buildvcs=false -c -o "$DSH_BUILD_DIR/adapter-tests" ./internal/adapter
  cd internal/adapter
  DSH_REAL_EXECUTABLE="$DSH_PROJECT_ROOT/node_modules/.bin/dsh" \
    DSH_EMBEDDING_TEST_EXECUTABLE="$DSH_BUILD_DIR/dsh-kagent" DSH_ARTIFACT_INTEGRATION=true \
    NO_PROXY=127.0.0.1,localhost "$DSH_BUILD_DIR/adapter-tests" \
    -test.v -test.failfast -test.run="${DSH_NATIVE_TEST_RUN:-.}" -test.timeout="${DSH_NATIVE_TEST_TIMEOUT:-1800s}" \
    | tee "$DSH_BUILD_DIR/reports/native.txt"
  ;;
 *) echo 'Usage: scripts/test.sh unit|node|native' >&2; exit 2 ;;
esac
