#!/usr/bin/env python3
"""Record or check the actual sources and binaries used by a stress matrix.

python3 scripts/stress_provenance.py record RESULT/source-provenance.json
python3 scripts/stress_provenance.py check RESULT/source-provenance.json
"""
import argparse
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import platform
import subprocess


def digest(path):
    h = hashlib.sha256()
    with path.open('rb') as f:
        for block in iter(lambda: f.read(1024 * 1024), b''):
            h.update(block)
    return h.hexdigest()


def inventory(root):
    files = [p for p in root.rglob('*.go') if 'test-results' not in p.relative_to(root).parts]
    files += [root/'go.mod', root/'go.sum']
    files += list((root/'scripts').glob('*.py')) + list((root/'scripts').glob('*.sh'))
    return {str(p.relative_to(root)): digest(p) for p in sorted(set(files))}


def binaries(root):
    names = ['stress/concurrency/concurrency', 'stress/context/context-stress', 'stress/rootcontext/rootcontext-stress']
    return {name: digest(root/name) for name in names if (root/name).is_file()}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('mode', choices=['record','check'])
    p.add_argument('file', type=Path)
    args = p.parse_args()
    root = Path(__file__).resolve().parent.parent
    sources, bins = inventory(root), binaries(root)
    if args.mode == 'record':
        if args.file.exists():
            raise FileExistsError(args.file)
        document = {
            'recorded_at_utc': dt.datetime.now(dt.timezone.utc).isoformat(),
            'root': str(root), 'go_version': subprocess.check_output(['go','version'], text=True).strip(),
            'platform': platform.platform(), 'architecture': platform.machine(),
            'available_cpus': len(os.sched_getaffinity(0)),
            'gomaxprocs_env': os.environ.get('GOMAXPROCS'),
            'sources_sha256': sources, 'binaries_sha256': bins,
        }
        args.file.parent.mkdir(parents=True, exist_ok=True)
        args.file.write_text(json.dumps(document, indent=2)+'\n')
        print(f'recorded {len(sources)} source/script files and {len(bins)} binaries: {args.file}')
    else:
        old = json.loads(args.file.read_text())
        changed = []
        for label, before, after in [('sources',old['sources_sha256'],sources), ('binaries',old['binaries_sha256'],bins)]:
            changed += [f'{label}:{key}' for key in sorted(set(before)|set(after)) if before.get(key) != after.get(key)]
        check = {'checked_at_utc':dt.datetime.now(dt.timezone.utc).isoformat(), 'unchanged':not changed, 'changed':changed}
        result = args.file.with_name('source-provenance-check.json')
        if result.exists():
            raise FileExistsError(result)
        result.write_text(json.dumps(check,indent=2)+'\n')
        print(json.dumps(check,indent=2))
        if changed:
            raise SystemExit(1)


if __name__ == '__main__':
    main()
