#!/usr/bin/env bash
set -euo pipefail
cd /home/ubuntu/go-agent-sdk
ROOT=/home/ubuntu/sdk-v07
OUT="$PWD/test-results/v07-20261207/matrix"
mkdir -p "$ROOT/bin" "$OUT"
go build -o "$ROOT/bin/concurrency" ./stress/concurrency
go build -o "$ROOT/bin/context-stress" ./stress/context
python3 - <<'PY'
from pathlib import Path
import json,hashlib,subprocess
root=Path('/home/ubuntu/sdk-v07'); out=Path('/home/ubuntu/go-agent-sdk/test-results/v07-20261207/matrix')
old=json.loads(Path('test-results/context-v06-20261207/matrix/manifest.json').read_text())
selected={'memory-c064','sqlite-c016','memory-tree-c008','context-memory-semantic-64','context-sqlite-semantic-40','context-default-limit8','context-memory-10min'}
cases=[]
for c in old['cases']:
 if c['name'] not in selected:continue
 args=c['command'];args[0]=str(root/'bin'/Path(args[0]).name)
 for flag,name in [('-out','result.json'),('-cpuprofile','cpu.pprof')]:args[args.index(flag)+1]=str(out/c['name']/name)
 cases.append(c)
manifest={'cwd':str(Path.cwd()),'notes':['Offline deterministic regression, not real model task success or provider SLA.','Seven existing v0.6 workload configurations unchanged except executable and output paths.','Legacy behavior retained: v0.7 opt-in policies are separately covered by unit and real Demo tasks.','May overlap other validation/model-network work: do not interpret timing differences as a controlled performance comparison.'], 'cases':cases}
(out/'manifest.json').write_text(json.dumps(manifest,indent=2)+'\n')
provenance={p.name:{'sha256':hashlib.sha256(p.read_bytes()).hexdigest(),'build_info':subprocess.check_output(['go','version','-m',str(p)],text=True)} for p in (root/'bin').iterdir()}
(out/'binaries.json').write_text(json.dumps(provenance,indent=2)+'\n')
PY
python3 scripts/run_stress_suite.py "$OUT/manifest.json" "$OUT"
echo '[regression pressure] all finite workloads settled'
