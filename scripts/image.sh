#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/common.sh"
# The pinned Debian converter dependency set is validated on linux/amd64.
export GOOS=linux GOARCH=amd64
bash scripts/build.sh
context=$(mktemp -d "${TMPDIR:-/tmp}/dsh-image-context.XXXXXX")
trap 'rm -rf "$context"' EXIT
mkdir -p "$context/bin" "$context/deploy"
cp Dockerfile package.json package-lock.json "$context/"
python3 - "$context" <<'PYCONTEXT'
from pathlib import Path
import shutil
import sys
sys.path.insert(0, 'scripts')
from source_manifest import runtime_resources
for source in runtime_resources(Path('.')):
    target = Path(sys.argv[1]) / source
    target.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(source, target)
PYCONTEXT
cp deploy/fetch-debs.mjs deploy/converter-package-lock.json "$context/deploy/"
cp "$DSH_BUILD_DIR/dsh-kagent" "$context/bin/dsh-kagent"
image=${DSH_IMAGE:-dsh-kagent:dev}
docker build --platform linux/amd64 --network="${DSH_DOCKER_NETWORK:-host}" \
  --build-arg HTTP_PROXY --build-arg HTTPS_PROXY --build-arg http_proxy --build-arg https_proxy \
  --build-arg "DSH_BUILD_DOWNLOAD_PROXY=${DSH_BUILD_DOWNLOAD_PROXY:-false}" \
  -t "$image" "$context"
expected=$(sha256sum "$DSH_BUILD_DIR/dsh-kagent" | cut -d ' ' -f 1)
actual=$(docker run --rm --entrypoint sha256sum "$image" /usr/local/bin/dsh-kagent | cut -d ' ' -f 1)
[[ "$actual" == "$expected" ]] || { echo 'Packaged binary does not match the local build' >&2; exit 1; }
printf 'Image built and binary verified: %s\n' "$image"
