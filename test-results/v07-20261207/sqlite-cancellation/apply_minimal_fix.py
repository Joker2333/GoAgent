from pathlib import Path
import difflib
root = Path(__file__).resolve().parent
copy = root / 'sdk-copy'
changes = {
'adapters/sqlite/sqlite.go': [
    ('\ttx, err := s.db.BeginTx(ctx, nil)\n', '\t// The Store owns transaction completion. A cancelable BeginTx lets\n\t// database/sql race this defer: ErrTxDone does not await driver rollback.\n\t// Keep individual SQL calls cancelable using the original ctx.\n\ttx, err := s.db.BeginTx(context.WithoutCancel(ctx), nil)\n'),
    ('\tif err = s.commit(tx); err != nil {\n', '\t// BeginTx no longer checks caller cancellation implicitly at Commit.\n\tif err = ctx.Err(); err != nil {\n\t\treturn err\n\t}\n\tif err = s.commit(tx); err != nil {\n'),
],
'adapters/sqlite/cache.go': [
    ('\ttx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})\n', '\t// Own rollback synchronously, including cancellation on a cache miss.\n\ttx, err := s.db.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{ReadOnly: true})\n'),
    ('\tif err := s.commit(tx); err != nil {\n', '\tif err := ctx.Err(); err != nil {\n\t\treturn agent.State{}, err\n\t}\n\tif err := s.commit(tx); err != nil {\n'),
]
}
patch = []
for name, replacements in changes.items():
    p = copy / name
    old = p.read_text()
    new = old
    for a,b in replacements:
        assert new.count(a) == 1, (name,a,new.count(a))
        new = new.replace(a,b)
    p.write_text(new)
    patch.extend(difflib.unified_diff(old.splitlines(True), new.splitlines(True), fromfile='a/'+name, tofile='b/'+name))
(root/'minimal-fix.patch').write_text(''.join(patch))
print('Only the isolated SDK copy was modified.')
