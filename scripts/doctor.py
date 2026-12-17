#!/usr/bin/env python3
"""Read local prerequisite status. Does not install tools or contact Kubernetes."""
import json
import os
from pathlib import Path
import shutil
import subprocess

root = Path(__file__).resolve().parents[1]
status = {}
for name in ('go', 'node', 'npm', 'make', 'git', 'docker', 'python3', 'bwrap', 'ffprobe', 'tesseract', 'soffice'):
    command = os.environ.get('DSH_GO', name) if name == 'go' else name
    status[name] = shutil.which(command)
versions = {}
for name, args in {'go': ['version'], 'node': ['--version'], 'npm': ['--version']}.items():
    if status[name]:
        env = {**os.environ, 'GOTOOLCHAIN': 'local'} if name == 'go' else None
        result = subprocess.run([status[name], *args], capture_output=True, text=True, timeout=15, env=env)
        versions[name] = result.stdout.strip()
go_environment = {}
if status['go']:
    result = subprocess.run([status['go'], 'env', '-json', 'GOPROXY', 'GOSUMDB', 'GOMODCACHE'],
                            capture_output=True, text=True, timeout=15,
                            env={**os.environ, 'GOTOOLCHAIN': 'local'})
    if result.returncode == 0:
        go_environment = json.loads(result.stdout)
print(json.dumps({'project': str(root), 'tools': status, 'versions': versions,
                  'pinned_dsh_installed': (root / 'node_modules/.bin/dsh').is_file(),
                  'go_environment': go_environment}, indent=2))
