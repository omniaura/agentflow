// Package afvfs is a small, bounded virtual file system for agent runs: the
// workspace an orchestrator and its subagent tasks share for one run.
//
// FS is the interface hosts implement or plug in: read, write, list and
// stat, with paths that are always absolute, slash-separated and clean.
// Memory is an in-memory FS with size and file-count limits, discarded with
// the run unless the host keeps it. Hosts with their own virtual file system
// implement FS over it. The package has no dependencies, so generated code
// can import it and af eject can copy it.
package afvfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// Info describes a file or directory.
type Info struct {
	// Path is the clean absolute path.
	Path string `json:"path"`
	// Size is the file's length in bytes; 0 for a directory.
	Size int64 `json:"size"`
	Dir  bool  `json:"dir,omitempty"`
}

// FS is a workspace. Paths are cleaned with Clean before use: relative
// paths are taken from the root, and paths that try to climb out of it are
// refused. Directories exist implicitly while they hold a file. Missing
// files are errors that match fs.ErrNotExist; implementations must be safe
// for concurrent use, since parallel tasks share one workspace.
type FS interface {
	ReadFile(ctx context.Context, name string) ([]byte, error)
	// WriteFile creates or replaces a file, creating its directories.
	WriteFile(ctx context.Context, name string, data []byte) error
	// ReadDir lists a directory's entries, sorted by path.
	ReadDir(ctx context.Context, name string) ([]Info, error)
	Stat(ctx context.Context, name string) (Info, error)
}

var (
	// ErrInvalidPath is a path that is empty, too long, holds control
	// characters or backslashes, or climbs with "..".
	ErrInvalidPath = errors.New("afvfs: invalid path")
	// ErrTooLarge is a file over Limits.MaxFileBytes.
	ErrTooLarge = errors.New("afvfs: file too large")
	// ErrFull is a write past Limits.MaxTotalBytes or Limits.MaxFiles.
	ErrFull = errors.New("afvfs: workspace full")
	// ErrIsDir and ErrNotDir are a file operation on a directory, and a
	// path through a file.
	ErrIsDir  = errors.New("afvfs: is a directory")
	ErrNotDir = errors.New("afvfs: not a directory")
)

// Limits bound a Memory workspace. Zero fields take the defaults.
type Limits struct {
	// MaxFileBytes caps one file; default 1 MiB.
	MaxFileBytes int64
	// MaxTotalBytes caps all files together; default 16 MiB.
	MaxTotalBytes int64
	// MaxFiles caps the number of files; default 1024.
	MaxFiles int
	// MaxPathBytes caps a path's length; default 512.
	MaxPathBytes int
}

// Default limits.
const (
	DefaultMaxFileBytes  = 1 << 20
	DefaultMaxTotalBytes = 16 << 20
	DefaultMaxFiles      = 1024
	DefaultMaxPathBytes  = 512
)

func (l Limits) withDefaults() Limits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = DefaultMaxFiles
	}
	if l.MaxPathBytes <= 0 {
		l.MaxPathBytes = DefaultMaxPathBytes
	}
	return l
}

// Clean returns name as a clean absolute path: "a/b" and "/a//b/" are
// "/a/b", and "" or "." is "/". It refuses ".." elements rather than
// clamping them at the root, NUL and other control characters, backslashes,
// invalid UTF-8, and paths over DefaultMaxPathBytes.
func Clean(name string) (string, error) {
	return clean(name, DefaultMaxPathBytes)
}

func clean(name string, max int) (string, error) {
	if len(name) > max {
		return "", fmt.Errorf("%w: %d bytes, the limit is %d", ErrInvalidPath, len(name), max)
	}
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("%w: not valid UTF-8", ErrInvalidPath)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "", fmt.Errorf("%w: %q holds a control character or backslash", ErrInvalidPath, name)
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", fmt.Errorf("%w: %q climbs with ..", ErrInvalidPath, name)
		}
	}
	return path.Clean("/" + name), nil
}

// Within reports whether clean path p is dir or inside it. dir may end in a
// slash.
func Within(p, dir string) bool {
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// Memory is an in-memory FS bounded by Limits. The zero value is not
// usable; call NewMemory.
type Memory struct {
	limits Limits
	mu     sync.RWMutex
	files  map[string][]byte
	total  int64
}

// NewMemory returns an empty in-memory workspace bounded by limits.
func NewMemory(limits Limits) *Memory {
	return &Memory{limits: limits.withDefaults(), files: map[string][]byte{}}
}

// Limits returns the workspace's limits, with defaults filled in.
func (m *Memory) Limits() Limits { return m.limits }

func (m *Memory) clean(op, name string) (string, error) {
	p, err := clean(name, m.limits.MaxPathBytes)
	if err != nil {
		return "", &fs.PathError{Op: op, Path: name, Err: err}
	}
	return p, nil
}

// isDir reports whether a file lies under p. The caller holds mu.
func (m *Memory) isDir(p string) bool {
	if p == "/" {
		return true
	}
	prefix := p + "/"
	for f := range m.files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func (m *Memory) ReadFile(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := m.clean("read", name)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.files[p]
	if !ok {
		if m.isDir(p) {
			return nil, &fs.PathError{Op: "read", Path: p, Err: ErrIsDir}
		}
		return nil, &fs.PathError{Op: "read", Path: p, Err: fs.ErrNotExist}
	}
	return append([]byte(nil), b...), nil
}

func (m *Memory) WriteFile(ctx context.Context, name string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := m.clean("write", name)
	if err != nil {
		return err
	}
	if p == "/" {
		return &fs.PathError{Op: "write", Path: p, Err: ErrIsDir}
	}
	if int64(len(data)) > m.limits.MaxFileBytes {
		return &fs.PathError{Op: "write", Path: p, Err: fmt.Errorf("%w: %d bytes, the limit is %d", ErrTooLarge, len(data), m.limits.MaxFileBytes)}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDir(p) {
		return &fs.PathError{Op: "write", Path: p, Err: ErrIsDir}
	}
	for dir := path.Dir(p); dir != "/"; dir = path.Dir(dir) {
		if _, ok := m.files[dir]; ok {
			return &fs.PathError{Op: "write", Path: p, Err: fmt.Errorf("%w: %s is a file", ErrNotDir, dir)}
		}
	}
	old, exists := m.files[p]
	if !exists && len(m.files) >= m.limits.MaxFiles {
		return &fs.PathError{Op: "write", Path: p, Err: fmt.Errorf("%w: %d files, the limit", ErrFull, m.limits.MaxFiles)}
	}
	total := m.total - int64(len(old)) + int64(len(data))
	if total > m.limits.MaxTotalBytes {
		return &fs.PathError{Op: "write", Path: p, Err: fmt.Errorf("%w: %d bytes in all, the limit is %d", ErrFull, total, m.limits.MaxTotalBytes)}
	}
	m.files[p] = append([]byte(nil), data...)
	m.total = total
	return nil
}

func (m *Memory) ReadDir(ctx context.Context, name string) ([]Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := m.clean("readdir", name)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.files[p]; ok {
		return nil, &fs.PathError{Op: "readdir", Path: p, Err: ErrNotDir}
	}
	prefix := strings.TrimSuffix(p, "/") + "/"
	entries := map[string]Info{}
	for f, b := range m.files {
		rest, ok := strings.CutPrefix(f, prefix)
		if !ok {
			continue
		}
		child, _, nested := strings.Cut(rest, "/")
		cp := prefix + child
		if nested {
			entries[cp] = Info{Path: cp, Dir: true}
		} else {
			entries[cp] = Info{Path: cp, Size: int64(len(b))}
		}
	}
	if len(entries) == 0 && p != "/" {
		return nil, &fs.PathError{Op: "readdir", Path: p, Err: fs.ErrNotExist}
	}
	out := make([]Info, 0, len(entries))
	for _, e := range entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (m *Memory) Stat(ctx context.Context, name string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	p, err := m.clean("stat", name)
	if err != nil {
		return Info{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if b, ok := m.files[p]; ok {
		return Info{Path: p, Size: int64(len(b))}, nil
	}
	if m.isDir(p) {
		return Info{Path: p, Dir: true}, nil
	}
	return Info{}, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
}

type fsKey struct{}

// WithFS returns ctx carrying the workspace fsys, for the tools of a run:
// a host tool such as run_code reads and writes files through
// FromContext(ctx).
func WithFS(ctx context.Context, fsys FS) context.Context {
	return context.WithValue(ctx, fsKey{}, fsys)
}

// FromContext returns the workspace of ctx, or nil. Inside a subagent task
// it is the task's view: relative paths resolve in the task's folder, and
// writes outside it are refused.
func FromContext(ctx context.Context) FS {
	fsys, _ := ctx.Value(fsKey{}).(FS)
	return fsys
}

// Walk calls fn for every file under dir, in path order, stopping at the
// first error fn returns, which it returns as is. A subdirectory that
// can't be listed for lack of permission, such as one a View hides, is
// skipped.
func Walk(ctx context.Context, fsys FS, dir string, fn func(Info) error) error {
	entries, err := fsys.ReadDir(ctx, dir)
	if err != nil {
		return err
	}
	return walk(ctx, fsys, entries, fn)
}

func walk(ctx context.Context, fsys FS, entries []Info, fn func(Info) error) error {
	for _, e := range entries {
		if !e.Dir {
			if err := fn(e); err != nil {
				return err
			}
			continue
		}
		sub, err := fsys.ReadDir(ctx, e.Path)
		if errors.Is(err, fs.ErrPermission) {
			continue // A view hides it.
		}
		if err != nil {
			return err
		}
		if err := walk(ctx, fsys, sub, fn); err != nil {
			return err
		}
	}
	return nil
}
