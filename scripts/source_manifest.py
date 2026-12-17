"""Runtime source identity shared by local validation and release scripts."""
from pathlib import Path
import hashlib


def runtime_resources(root):
    root = Path(root)
    return sorted(path for path in (root / 'runtime').rglob('*')
                  if path.is_file() and path.suffix in ('.mjs', '.py') and '__pycache__' not in path.parts)


def source_paths(root):
    root = Path(root)
    go = [path for folder in ('cmd', 'internal') for path in (root / folder).rglob('*.go')
          if not path.name.endswith('_test.go')]
    fixed = [root / name for name in ('go.mod', 'go.sum', 'package.json', 'package-lock.json',
              'deploy/fetch-debs.mjs', 'deploy/converter-package-lock.json',
              'Dockerfile')]
    return sorted(go + fixed + runtime_resources(root))


def source_digest(root):
    root = Path(root)
    digest = hashlib.sha256()
    for path in source_paths(root):
        data = path.read_bytes()
        digest.update(str(path.relative_to(root)).encode() + b'\0' + str(len(data)).encode() + b'\0' + data)
    return digest.hexdigest()
