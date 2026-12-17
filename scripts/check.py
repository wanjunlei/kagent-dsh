#!/usr/bin/env python3
"""Syntax-only checks: no imports of fixture servers and no cluster changes."""
import ast
import json
from pathlib import Path
import subprocess

root = Path(__file__).resolve().parents[1]
areas = [root / name for name in ('cmd', 'internal', 'runtime', 'deploy', 'tests', 'scripts', 'examples')]
files = [path for area in areas for path in area.rglob('*') if path.is_file() and '__pycache__' not in path.parts]
files += [root / 'package.json', root / 'package-lock.json']
counts = {'json': 0, 'python': 0, 'shell': 0, 'javascript': 0}
for path in sorted(files):
    if path.suffix == '.json':
        json.loads(path.read_text()); counts['json'] += 1
    elif path.suffix == '.py':
        ast.parse(path.read_text(), filename=str(path)); counts['python'] += 1
    elif path.suffix == '.sh':
        subprocess.run(['bash', '-n', str(path)], check=True); counts['shell'] += 1
    elif path.suffix == '.mjs':
        subprocess.run(['node', '--check', str(path)], check=True, stdout=subprocess.DEVNULL); counts['javascript'] += 1
print(json.dumps({'status': 'passed', 'syntax_checks': counts}))
