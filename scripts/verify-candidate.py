#!/usr/bin/env python3
"""Verify a local candidate without borrowing deployed-image acceptance."""
import collections
import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess

root = Path(__file__).resolve().parents[1]
build_dir = Path(os.environ.get('DSH_BUILD_DIR', str(root / '.build')))
if not build_dir.is_absolute():
    build_dir = root / build_dir
sha = lambda p: hashlib.sha256(p.read_bytes()).hexdigest()
from source_manifest import source_digest, runtime_resources
source_sha = source_digest(root)
report_dir = build_dir / 'reports'
rows = [json.loads(line) for line in (report_dir / 'unit.jsonl').read_text().splitlines() if line.startswith('{')]
unit = collections.Counter(row['Action'] for row in rows if 'Test' in row)
assert unit['pass'] and not unit['fail'] and not unit['skip'] and not any(row['Action'] == 'fail' for row in rows), unit
node = (report_dir / 'node.tap').read_text()
assert all(re.search(r'^# '+name+r' 0$', node, re.M) for name in ('fail','skipped','cancelled'))
native = (report_dir / 'native.txt').read_text()
assert native.rstrip().endswith('PASS') and '--- FAIL:' not in native and '--- SKIP:' not in native
listed = subprocess.check_output([str(build_dir / 'adapter-tests'), '-test.list', '.'], cwd=root / 'internal/adapter', text=True)
expected = {name for name in listed.splitlines() if re.fullmatch(r'Test\w+', name)}
executed = set(re.findall(r'^=== RUN   (Test\w+)$', native, re.M))
assert expected and expected == executed, {'missing_native_tests': sorted(expected - executed)}
packaged = (report_dir / 'contract-image.txt').read_text()
assert packaged.rstrip().endswith('PASS') and '--- FAIL:' not in packaged and '--- SKIP:' not in packaged
for mode in ('standard', 'custom', 'reject-partial-empty', 'reject-all-empty', 'cancel'):
    required = 'PASS: TestRealDSHA2AQuestionContract/' + mode
    assert required in native and required in packaged, mode
image = os.environ.get('DSH_IMAGE', 'dsh-kagent:dev')
image_id = subprocess.check_output(['docker', 'image', 'inspect', image, '--format', '{{.Id}}'], text=True).strip()
binary = sha(build_dir / 'dsh-kagent')
packaged_binary = subprocess.check_output(['docker', 'run', '--rm', '--entrypoint', 'sha256sum', image, '/usr/local/bin/dsh-kagent'], text=True).split()[0]
assert binary == packaged_binary
resources = {str(path.relative_to(root)): sha(path) for path in runtime_resources(root)}
packaged_resources = subprocess.check_output(['docker', 'run', '--rm', '--entrypoint', 'sha256sum', image,
    *['/opt/dsh/' + path for path in resources]], text=True)
assert {line.split()[1].removeprefix('/opt/dsh/'): line.split()[0]
        for line in packaged_resources.splitlines()} == resources
for legacy, target in [('/opt/dsh/kagent-instructions.mjs', 'runtime/plugins/kagent.mjs'),
                       ('/opt/dsh/tools/dsh-convert.py', '../runtime/converters/dsh-convert.py')]:
    assert subprocess.check_output(['docker', 'run', '--rm', '--entrypoint', 'readlink', image, legacy], text=True).strip() == target
node_image = (report_dir / 'node-image.tap').read_text()
assert all(re.search(r'^# '+name+r' 0$', node_image, re.M) for name in ('fail', 'skipped', 'cancelled'))
assert re.search(r'^# pass (\d+)$', node_image, re.M)[1] == re.search(r'^# pass (\d+)$', node, re.M)[1]
summary = {'status': 'passed', 'recorded_at': datetime.datetime.now(datetime.timezone.utc).isoformat(),
           'scope': 'local runtime candidate; not deployed-image or Actor/browser acceptance',
           'runtime_source_sha256': source_sha, 'runtime_binary_sha256': binary,
           'image': image, 'image_id': image_id, 'image_binary_verified': True,
           'runtime_resources': resources, 'packaged_runtime_resources_verified': True,
           'legacy_image_entrypoints_verified': True, 'packaged_node_tests': int(re.search(r'^# pass (\d+)$', node_image, re.M)[1]),
           'go_unit_tests_and_subtests': unit['pass'], 'node_tests': int(re.search(r'^# pass (\d+)$', node, re.M)[1]),
           'native_top_level_tests': len(executed), 'native_tests_and_subtests': len(re.findall(r'^\s*--- PASS:', native, re.M)),
           'native_skips': 0, 'packaged_contract_cases': ['standard', 'custom', 'reject-partial-empty', 'reject-all-empty', 'cancel'],
           'empty_answers_rejected_by_stock_sdk': True,
           'reports': {name: sha(report_dir / name) for name in ('unit.jsonl', 'node.tap', 'node-image.tap', 'native.txt', 'contract-image.txt')},
           'test_driver_sha256': sha(build_dir / 'adapter-tests'),
           'packaged_test_driver_sha256': sha(build_dir / 'contract-image-tests'), 'cluster_deployed': False,
           'new_actor_or_browser_acceptance_executed': False, 'old_image_reports_reused_for_candidate': False}
(build_dir / 'candidate.json').write_text(json.dumps(summary, indent=2) + '\n')
print(json.dumps(summary, indent=2))
