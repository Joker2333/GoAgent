#!/usr/bin/env python3
"""Summarize already-completed local verification logs, with no network calls."""
import collections
import json
import os
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
results = ROOT / os.environ.get('RESULT_DIR', 'test-results')
records = [json.loads(line) for line in (results / 'unit.jsonl').read_text().splitlines() if line.strip()]
passed = [r for r in records if r.get('Action') == 'pass' and r.get('Test')]
skipped = [r for r in records if r.get('Action') == 'skip' and r.get('Test')]
failed = [r for r in records if r.get('Action') == 'fail']
blocks = {}
for line in (results / 'coverage.out').read_text().splitlines()[1:]:
    location, statements, count = line.split()
    key = (location, int(statements))
    blocks[key] = max(blocks.get(key, 0), int(count))
coverage = collections.defaultdict(lambda: [0, 0])
for (location, statements), count in blocks.items():
    file = location.split(':')[0]
    relative = file.removeprefix('github.com/Joker2333/GoAgent/go-agent-sdk/')
    if relative.startswith('adapters/'):
        group = '/'.join(relative.split('/')[:2])
    elif relative.startswith('examples/'):
        group = '/'.join(relative.split('/')[:2])
    elif relative.startswith(('stress/', 'internal/', 'cmd/')):
        group = '/'.join(relative.split('/')[:2])
    elif relative.startswith(('kit/', 'skills/', 'toolkit/')):
        group = relative.split('/')[0]
    else:
        group = '核心运行时'
    coverage[group][1] += statements
    if count > 0:
        coverage[group][0] += statements

def percent(covered, total):
    return round(100 * covered / total, 1) if total else 0.0

all_covered = sum(v[0] for v in coverage.values())
all_statements = sum(v[1] for v in coverage.values())
sdk = [v for k, v in coverage.items() if not k.startswith(('examples/', 'stress/', 'cmd/'))]
summary = {
    'environment': (results / 'environment.txt').read_text().strip().splitlines(),
    'top_level_passed': sum('/' not in r['Test'] for r in passed),
    'passed_including_subtests': len(passed),
    'skipped': [{'package': r['Package'], 'test': r['Test']} for r in skipped],
    'failed': len(failed),
    'passed_by_package': dict(collections.Counter(r['Package'] for r in passed)),
    'coverage_percent_all_including_demo': percent(all_covered, all_statements),
    'coverage_percent_sdk_excluding_demo': percent(sum(v[0] for v in sdk), sum(v[1] for v in sdk)),
    'coverage_percent_sdk_excluding_examples_and_stress': percent(sum(v[0] for v in sdk), sum(v[1] for v in sdk)),
    'coverage_percent_sdk_excluding_examples_stress_and_cmd': percent(sum(v[0] for v in sdk), sum(v[1] for v in sdk)),
    'coverage_note': 'SDK coverage excludes examples, stress harnesses and cmd hosts; older excluding_demo and excluding_examples_and_stress keys are retained as aliases. Optional kit/skills/toolkit packages are not merged into the core runtime.',
    'coverage_percent_by_package': {k: percent(*v) for k, v in sorted(coverage.items())},
}
(results / 'summary.json').write_text(json.dumps(summary, ensure_ascii=False, indent=2) + '\n')
print(json.dumps(summary, ensure_ascii=False, indent=2))
if failed:
    raise SystemExit('unit log contains test failures')
