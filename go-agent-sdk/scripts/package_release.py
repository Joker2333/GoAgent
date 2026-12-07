#!/usr/bin/env python3
"""Package source and evidence with a per-file SHA256 manifest; never overwrite."""
import argparse
import hashlib
from pathlib import Path
import re
import zipfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--version', required=True)
    parser.add_argument('--output-dir', required=True)
    args = parser.parse_args()
    if not re.fullmatch(r'[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?', args.version):
        parser.error('version must be a semantic version without a v prefix')
    root = Path(__file__).resolve().parents[1]
    output = Path(args.output_dir).resolve()
    output.mkdir(parents=True, exist_ok=True)
    archive = output / f'Go_Agent_Runtime_SDK_v{args.version}.zip'
    checksum = archive.with_suffix(archive.suffix + '.sha256')
    if archive.exists() or checksum.exists():
        parser.error(f'release target already exists: {archive}')
    if output == root or root in output.parents:
        parser.error('output directory must be outside the source tree')
    files = []
    for path in sorted(root.rglob('*')):
        relative = path.relative_to(root)
        if any(part in {'.git', '__pycache__', 'node_modules', '.venv'} for part in relative.parts):
            continue
        if path.is_symlink():
            parser.error(f'refusing source-tree symlink: {relative}')
        if path.is_file() and relative.as_posix() != 'MANIFEST.sha256':
            files.append((relative.as_posix(), path))
    manifest = root / 'MANIFEST.sha256'
    manifest.write_text(''.join(f'{hashlib.sha256(path.read_bytes()).hexdigest()}  {name}\n' for name, path in files))
    files.append(('MANIFEST.sha256', manifest))
    with zipfile.ZipFile(archive, 'x', compression=zipfile.ZIP_DEFLATED, compresslevel=9) as bundle:
        for name, path in sorted(files):
            bundle.write(path, 'go-agent-sdk/' + name)
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    checksum.write_text(f'{digest}  {archive.name}\n')
    print(f'{archive}\n{archive.stat().st_size} bytes\nSHA256 {digest}\n{len(files)} files')


if __name__ == '__main__':
    main()
