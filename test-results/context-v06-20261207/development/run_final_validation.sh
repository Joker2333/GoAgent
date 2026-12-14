#!/usr/bin/env bash
set -euo pipefail
cd /home/ubuntu/go-agent-sdk
ROOT=/home/ubuntu/sdk-v06
EVIDENCE="$PWD/test-results/context-v06-20261207"
mkdir -p "$EVIDENCE/validation-final" "$ROOT/bin" "$ROOT/legacy-binaries"
# Keep old executable evidence instead of silently running or overwriting it.
for name in stress/concurrency/concurrency stress/context/context-stress stress/rootcontext/rootcontext-stress; do
  if [[ -f "$name" ]]; then mv "$name" "$ROOT/legacy-binaries/$(basename "$name")"; fi
done
cp docs/VALIDATION.md docs/history/VALIDATION-v0.5.md
printf '[final] build tested binaries\n'
go build -o "$ROOT/bin/concurrency" ./stress/concurrency
go build -o "$ROOT/bin/context-stress" ./stress/context
go build -o "$ROOT/bin/rootcontext-stress" ./stress/rootcontext
python3 scripts/stress_provenance.py record "$EVIDENCE/source-provenance.json"
python3 - <<'PY'
import json,hashlib,subprocess
from pathlib import Path
root=Path('/home/ubuntu/sdk-v06/bin')
out=Path('/home/ubuntu/go-agent-sdk/test-results/context-v06-20261207/actual-binaries.json')
out.write_text(json.dumps({p.name:{'path':str(p),'sha256':hashlib.sha256(p.read_bytes()).hexdigest(),'go_build_info':subprocess.check_output(['go','version','-m',str(p)],text=True)} for p in sorted(root.iterdir()) if p.name in {'concurrency','context-stress','rootcontext-stress'}},indent=2)+'\n')
PY
printf '[final] full verification before measured pressure\n'
RESULT_DIR="$EVIDENCE/validation-final" bash scripts/verify.sh 2>&1 | tee "$EVIDENCE/validation-final/run.log"
printf '[final] prepare unchanged 15-case matrix\n'
python3 scripts/make_stress_manifest.py "$EVIDENCE/matrix"
python3 - <<'PY'
import json
from pathlib import Path
p=Path('/home/ubuntu/go-agent-sdk/test-results/context-v06-20261207/matrix/manifest.json')
d=json.loads(p.read_text());p.with_name('generated-original-manifest.json').write_text(json.dumps(d,indent=2)+'\n')
for c in d['cases']: c['command'][0]='/home/ubuntu/sdk-v06/bin/'+Path(c['command'][0]).name
d['notes'].append('v0.6: only executable paths changed to independently built binaries; all 15 workload flags, timeouts and resource guards unchanged. Actual hashes: ../actual-binaries.json. Source frozen before tests and checked after matrix.')
p.write_text(json.dumps(d,indent=2)+'\n')
PY
python3 scripts/run_stress_suite.py "$EVIDENCE/matrix/manifest.json" "$EVIDENCE/matrix" 2>&1 | tee "$EVIDENCE/matrix/run.log"
python3 scripts/analyze_stress.py "$EVIDENCE/matrix"
python3 scripts/stress_provenance.py check "$EVIDENCE/source-provenance.json"
printf '[final] finished frozen verification and full matrix\n'
