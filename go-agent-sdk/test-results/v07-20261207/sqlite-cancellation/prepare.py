from pathlib import Path
import shutil, json, hashlib
root = Path(__file__).resolve().parent
src = Path('/home/ubuntu/go-agent-sdk')
copy = root / 'sdk-copy'
copy.mkdir()
# No live output, binaries, profiles, or evidence are copied or changed.
for p in src.rglob('*'):
    relative = p.relative_to(src)
    if relative.parts[0] in {'test-results', 'runs', 'profiles', '.git', 'node_modules'}:
        continue
    if p.is_file() and (p.suffix in {'.go', '.json', '.yaml', '.yml', '.md'} or p.name in {'go.mod', 'go.sum'}):
        out = copy / relative
        out.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(p, out)
original = Path('/usr/local/go/src/database/sql/sql.go')
text = original.read_text()
# Widen exactly the valid scheduling window after done CAS, before driver rollback.
needle = '\tif rollbackHook != nil {\n\t\trollbackHook()\n\t}\n'
assert text.count(needle) == 1
text = text.replace(needle, needle + '\n\tif gate := diagnosisRollbackGate.Load(); gate != nil && tx.ctx.Err() != nil {\n\t\tgate.once.Do(func() { close(gate.Entered); <-gate.Release })\n\t}\n')
needle = '\t\ttxi, err = ctxDriverBegin(ctx, opts, dc.ci)\n'
assert text.count(needle) == 1
text = text.replace(needle, '\t\tif hook := diagnosisBeginHook.Load(); hook != nil { (*hook)(ctx) }\n' + needle)
text += '''
// Diagnosis-only instrumentation; never a proposed Go/SDK production change.
type DiagnosisRollbackGate struct {
    Entered chan struct{}
    Release chan struct{}
    once sync.Once
}
var diagnosisRollbackGate atomic.Pointer[DiagnosisRollbackGate]
var diagnosisBeginHook atomic.Pointer[func(context.Context)]
func DiagnosisSetRollbackGate(g *DiagnosisRollbackGate) { diagnosisRollbackGate.Store(g) }
func DiagnosisSetBeginHook(f *func(context.Context)) { diagnosisBeginHook.Store(f) }
'''
overlay = root / 'stdlib-sql-overlay.go'
overlay.write_text(text)
(root / 'overlay.json').write_text(json.dumps({'Replace': {str(original): str(overlay)}}, indent=2) + '\n')
(root / 'stdlib-source.sha256').write_text(hashlib.sha256(original.read_bytes()).hexdigest() + '  ' + str(original) + '\n')
print('Created', copy, 'and', overlay)
