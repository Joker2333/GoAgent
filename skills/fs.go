package skills

import (
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
)

// LoadFS reads immediate skill directories under root, each with SKILL.md.
// root must be an fs.ValidPath ("." allowed), with no backslashes. Links in
// any inspected root component, skill directory or SKILL.md are rejected.
// The supplied FS is a HOST capability: it must accurately report file modes,
// not hide symlinks, and remain stable during loading. For local Linux paths,
// prefer LoadDir, which also prevents symlink-swap races with openat/no-follow.
// Referenced resources are not opened or executed in this version.
func LoadFS(fsys fs.FS, root string, opts ...Option) (*Registry, error) {
	l, err := loadLimits(opts)
	if err != nil {
		return nil, err
	}
	if fsys == nil || !fs.ValidPath(root) || strings.Contains(root, "\\") {
		return nil, fmt.Errorf("%w: invalid FS or root %q", ErrInvalid, root)
	}
	if root != "." {
		parent := "."
		for _, component := range strings.Split(root, "/") {
			entries, err := boundedDir(fsys, parent, l.Entries)
			if err != nil {
				return nil, err
			}
			found := false
			for _, e := range entries {
				if e.Name() == component {
					if e.Type()&fs.ModeSymlink != 0 || !e.IsDir() {
						return nil, fmt.Errorf("%w: root component %q is not a real directory", ErrInvalid, component)
					}
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("%w: root component %q", ErrNotFound, component)
			}
			parent = path.Join(parent, component)
		}
	}
	entries, err := boundedDir(fsys, root, l.Entries)
	if err != nil {
		return nil, err
	}
	sources := make([]Source, 0)
	total := 0
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: symlink %q", ErrInvalid, entry.Name())
		}
		if !entry.IsDir() {
			continue
		}
		if !validName(entry.Name()) {
			return nil, fmt.Errorf("%w: directory name %q", ErrInvalid, entry.Name())
		}
		if len(sources) >= l.Skills {
			return nil, fmt.Errorf("%w: skill count > %d", ErrLimit, l.Skills)
		}
		dir := path.Join(root, entry.Name())
		children, err := boundedDir(fsys, dir, l.Entries)
		if err != nil {
			return nil, err
		}
		found := false
		for _, child := range children {
			if child.Name() == "SKILL.md" {
				if !child.Type().IsRegular() {
					return nil, fmt.Errorf("%w: %s/SKILL.md is not a regular file", ErrInvalid, dir)
				}
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: %s/SKILL.md", ErrNotFound, dir)
		}
		budget := l.FileBytes
		if remaining := l.TotalBytes - total; remaining < budget {
			budget = remaining
		}
		data, err := boundedFile(fsys, path.Join(dir, "SKILL.md"), budget)
		if err != nil {
			return nil, err
		}
		total += len(data)
		sources = append(sources, Source{Name: entry.Name(), Content: data})
	}
	return loadSources(sources, l)
}

func boundedDir(fsys fs.FS, name string, limit int) ([]fs.DirEntry, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrInvalid, name)
	}
	rd, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil, fmt.Errorf("%w: FS directory %s must implement fs.ReadDirFile for bounded enumeration", ErrInvalid, name)
	}
	entries := make([]fs.DirEntry, 0)
	for {
		// A positive n is essential: fs.ReadDir/ReadDir(-1) may allocate an
		// unbounded collection before this package can enforce its budget.
		n := 32
		if n > limit+1-len(entries) {
			n = limit + 1 - len(entries)
		}
		batch, err := rd.ReadDir(n)
		if len(batch) > n || len(entries)+len(batch) > limit {
			return nil, fmt.Errorf("%w: directory %s entries > %d", ErrLimit, name, limit)
		}
		entries = append(entries, batch...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			return nil, fmt.Errorf("%w: directory %s returned no progress", ErrInvalid, name)
		}
	}
	return entries, nil
}

func boundedFile(fsys fs.FS, name string, limit int) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalid, name)
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("%w: %s bytes > %d (file/total budget)", ErrLimit, name, limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%w: %s bytes > %d (file/total budget)", ErrLimit, name, limit)
	}
	return data, nil
}
