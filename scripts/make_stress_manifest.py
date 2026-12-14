#!/usr/bin/env python3
"""Generate the measured 15-case finite matrix with paths for this checkout.

python3 scripts/make_stress_manifest.py test-results/stress-NEW
python3 scripts/run_stress_suite.py test-results/stress-NEW/manifest.json test-results/stress-NEW
"""
import argparse
import json
from pathlib import Path


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('output', type=Path)
    args = p.parse_args()
    root = Path(__file__).resolve().parent.parent
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    manifest = output / 'manifest.json'
    if manifest.exists():
        raise FileExistsError(f'refusing to overwrite {manifest}')
    cases = []

    def add(name, binary, flags, seconds):
        directory = output / name
        directory.mkdir(exist_ok=True)
        cases.append({'name': name, 'command': [str(root / binary)] + flags +
                      ['-cpuprofile', str(directory/'cpu.pprof'), '-out', str(directory/'result.json')],
                      'timeout_seconds': seconds, 'rss_limit_mib': 8192})

    for n in [1, 8, 32, 64]:
        add(f'memory-c{n:03d}', 'stress/concurrency/concurrency',
            ['-store','memory','-concurrency',str(n),'-tasks','64','-turns','4',
             '-tool-bytes','1024','-io-delay','0s','-timeout','4m'],300)
    for n in [1, 8, 16]:
        add(f'sqlite-c{n:03d}', 'stress/concurrency/concurrency',
            ['-store','sqlite','-concurrency',str(n),'-tasks','16','-turns','4',
             '-tool-bytes','1024','-io-delay','0s','-timeout','5m'],360)
    add('memory-io-c032', 'stress/concurrency/concurrency',
        ['-store','memory','-concurrency','32','-tasks','32','-turns','4',
         '-tool-bytes','1024','-io-delay','20ms','-timeout','4m'],300)
    add('memory-tree-c008', 'stress/concurrency/concurrency',
        ['-store','memory','-concurrency','8','-tasks','8','-children','4','-turns','4',
         '-tool-bytes','1024','-io-delay','10ms','-timeout','5m'],360)
    common = ['-duration','0','-step-delay','0','-payload-bytes','4096','-window','7000',
              '-keep-recent','1','-siblings','2','-state-limit-bytes','268435456']
    for mode in ['semantic', 'micro', 'disabled']:
        add(f'context-memory-{mode}-64', 'stress/context/context-stress',
            ['-store','memory','-mode',mode,'-turns','64','-timeout','6m']+common,450)
    add('context-sqlite-semantic-40', 'stress/context/context-stress',
        ['-store','sqlite','-mode','semantic','-turns','40','-timeout','8m']+common,570)
    add('context-default-limit8', 'stress/context/context-stress',
        ['-store','memory','-mode','semantic','-turns','30','-compact-limit','8','-timeout','45s']+common,100)
    add('context-memory-10min', 'stress/context/context-stress',
        ['-store','memory','-mode','semantic','-turns','100','-duration','10m','-timeout','13m',
         '-step-delay','2s','-siblings','1','-payload-bytes','2048','-window','12000',
         '-keep-recent','2','-state-limit-bytes','268435456'],900)
    document = {'cwd':str(root), 'notes':[
        'Offline deterministic models; all cases sequential.',
        'Concurrency latencies exclude semaphore queue wait; throughput includes full release-to-boundary time.',
        'All matrix cases use identical CPU profiling instrumentation; record the tested runtime source hashes alongside results.',
        'Limit8 is an intentional safety-boundary case; nonzero exit must be interpreted with the actual boundary.',
        '10min case includes 2s simulated inference pacing and one continuous child Run.'
    ], 'cases':cases}
    manifest.write_text(json.dumps(document,indent=2)+'\n')
    print(manifest)


if __name__ == '__main__':
    main()
