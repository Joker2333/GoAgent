// Package artifact implements a durable, scope-bound local agent.ArtifactStore.
// Each artifact is immutable and published with a synced directory rename;
// contents and stored scope metadata are verified on every read. IDs are opaque
// lookup keys, never authorization: Get requires the authenticated host Scope and
// an exact reference. This adapter requires a reliable local Unix filesystem with
// file/directory fsync and atomic same-filesystem rename. The host must control
// the directory and protect it from untrusted concurrent filesystem mutation;
// it is not a sandbox or a defense against an administrator rewriting files.
// Retention is "until-deleted": the host explicitly manages deletion and orphans.
package artifact

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

var (
	// ErrScope means the host scope does not own the stored artifact.
	ErrScope = errors.New("artifact scope mismatch")
	// ErrReference means a reference is malformed or differs from stored metadata.
	ErrReference = errors.New("invalid artifact reference")
	// ErrCorrupt means stored content or metadata failed integrity checks.
	ErrCorrupt = errors.New("artifact integrity failure")
)

// Store is a local durable artifact store. Concurrent Put/Get calls are safe.
// The authenticated scope supplied to Get must come from trusted host code.
type Store struct {
	mu       sync.Mutex
	root     string
	identity os.FileInfo
}

var _ agent.ArtifactStore = (*Store)(nil)

// Open creates or opens a controlled artifact directory. Its parent must exist.
// Relative paths and directory symlinks are resolved once at construction.
func Open(directory string) (*Store, error) {
	if directory == "" || strings.ContainsRune(directory, '\x00') {
		return nil, errors.New("artifact directory is required")
	}
	abs, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("dangling artifact directory symlink")
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
		if err != nil {
			return nil, fmt.Errorf("resolve artifact parent directory: %w", err)
		}
		root = filepath.Join(parent, filepath.Base(abs))
		if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		if err := syncDir(parent); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("artifact root must be a directory")
	}
	if err := syncDir(root); err != nil {
		return nil, err
	}
	return &Store{root: root, identity: info}, nil
}

// New is an alias for Open.
func New(directory string) (*Store, error) { return Open(directory) }

func (s *Store) checkRoot() error {
	info, err := os.Lstat(s.root)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, s.identity) {
		return fmt.Errorf("%w: artifact root replaced", ErrCorrupt)
	}
	return nil
}

func validScope(scope agent.Scope) bool {
	return scope.Namespace != "" && scope.Subject != "" && utf8.ValidString(scope.Namespace) && utf8.ValidString(scope.Subject)
}
func validHex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// Put durably writes a new immutable artifact before returning its reference.
// Input bytes are copied before hashing/writing; callers must not mutate them
// concurrently with the call. No content is deduplicated across scopes.
func (s *Store) Put(ctx context.Context, scope agent.Scope, contentType string, data []byte) (agent.Artifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return agent.Artifact{}, err
	}
	if !validScope(scope) {
		return agent.Artifact{}, ErrScope
	}
	if !utf8.ValidString(contentType) {
		return agent.Artifact{}, fmt.Errorf("%w: content type is not UTF-8", ErrReference)
	}
	if err := s.checkRoot(); err != nil {
		return agent.Artifact{}, err
	}
	content := append([]byte(nil), data...)
	digest := sha256.Sum256(content)
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return agent.Artifact{}, err
	}
	ref := agent.Artifact{ID: hex.EncodeToString(random[:]), Scope: scope, ContentType: contentType, Size: int64(len(content)), SHA256: hex.EncodeToString(digest[:]), Retention: "until-deleted", Durable: true}
	final := filepath.Join(s.root, ref.ID)
	if _, err := os.Lstat(final); err == nil {
		return agent.Artifact{}, errors.New("artifact ID collision")
	} else if !os.IsNotExist(err) {
		return agent.Artifact{}, err
	}
	staging, err := os.MkdirTemp(s.root, ".tmp-")
	if err != nil {
		return agent.Artifact{}, err
	}
	defer os.RemoveAll(staging)
	metadata, err := json.Marshal(ref)
	if err != nil {
		return agent.Artifact{}, err
	}
	if len(metadata) > 1024*1024 {
		return agent.Artifact{}, fmt.Errorf("%w: metadata exceeds 1 MiB", ErrReference)
	}
	if err := writeSynced(ctx, filepath.Join(staging, "content"), content); err != nil {
		return agent.Artifact{}, err
	}
	if err := writeSynced(ctx, filepath.Join(staging, "metadata.json"), metadata); err != nil {
		return agent.Artifact{}, err
	}
	if err := syncDir(staging); err != nil {
		return agent.Artifact{}, err
	}
	if err := ctx.Err(); err != nil {
		return agent.Artifact{}, err
	}
	// Existing artifacts are nonempty directories, so rename cannot overwrite
	// them, even in the astronomically unlikely event of concurrent ID collision.
	if err := os.Rename(staging, final); err != nil {
		return agent.Artifact{}, err
	}
	if err := syncDir(s.root); err != nil {
		return agent.Artifact{}, err
	}
	return ref, nil
}

// Get verifies authenticated ownership, all reference fields, size, and SHA-256.
// Returned bytes are detached. Traversal IDs, symlinks, and nonregular files are
// rejected; changing ref.Scope cannot confer access to another scope's content.
func (s *Store) Get(ctx context.Context, scope agent.Scope, ref agent.Artifact) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validScope(scope) || scope != ref.Scope {
		return nil, ErrScope
	}
	if !validHex(ref.ID) || !validHex(ref.SHA256) || ref.Size < 0 || !ref.Durable {
		return nil, ErrReference
	}
	if err := s.checkRoot(); err != nil {
		return nil, err
	}
	directory := filepath.Join(s.root, ref.ID)
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		return nil, agent.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: invalid artifact directory", ErrCorrupt)
	}
	metadata, err := readRegular(ctx, filepath.Join(directory, "metadata.json"), 1024*1024)
	if err != nil {
		return nil, err
	}
	var stored agent.Artifact
	if err := json.Unmarshal(metadata, &stored); err != nil {
		return nil, fmt.Errorf("%w: invalid metadata: %v", ErrCorrupt, err)
	}
	if stored.Scope != scope {
		return nil, ErrScope
	}
	if stored != ref {
		return nil, ErrReference
	}
	// The reference's persisted size bounds reads, preventing a tampered file
	// from causing an unbounded allocation. readRegular also checks exact size.
	content, err := readRegular(ctx, filepath.Join(directory, "content"), ref.Size)
	if err != nil {
		return nil, err
	}
	if int64(len(content)) != ref.Size {
		return nil, fmt.Errorf("%w: size mismatch", ErrCorrupt)
	}
	digest := sha256.Sum256(content)
	if hex.EncodeToString(digest[:]) != ref.SHA256 {
		return nil, fmt.Errorf("%w: checksum mismatch", ErrCorrupt)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return content, nil
}

func writeSynced(ctx context.Context, path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := data
		if len(chunk) > 64*1024 {
			chunk = chunk[:64*1024]
		}
		n, err := file.Write(chunk)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

func readRegular(ctx context.Context, path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: nonregular artifact file", ErrCorrupt)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%w: artifact file exceeds expected size", ErrCorrupt)
	}
	file, err := openReadNoFollow(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%w: artifact file replaced", ErrCorrupt)
	}
	var result []byte
	buffer := make([]byte, 64*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := file.Read(buffer)
		if int64(n) > limit-total {
			return nil, fmt.Errorf("%w: artifact file grew", ErrCorrupt)
		}
		total += int64(n)
		result = append(result, buffer[:n]...)
		if err == io.EOF {
			return result, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync artifact directory: %w", err)
	}
	return dir.Close()
}
