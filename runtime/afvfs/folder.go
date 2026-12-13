package afvfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"unicode/utf8"
)

// Folder is a portable directory of UTF-8 text files keyed by relative path.
// Hosts persist ownership and access grants separately. Files confer no tools.
type Folder map[string]string

// Open builds an isolated copy suitable for a generated agent's Workspace.
// The revision commits to the entry point and every path and file body. Hosts
// can compare it to an independently approved revision before exposing the FS.
// Callers must not mutate the input during Open.
func (f Folder) Open(ctx context.Context, entry string, limits Limits) (*Memory, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if _, ok := f[entry]; !ok {
		return nil, "", fs.ErrNotExist
	}
	m := NewMemory(limits)
	if len(f) > m.limits.MaxFiles {
		return nil, "", ErrFull
	}
	names := make([]string, 0, len(f))
	for name := range f {
		if !fs.ValidPath(name) || name == "." || len(name) >= m.limits.MaxPathBytes {
			return nil, "", ErrInvalidPath
		}
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	fmt.Fprintf(h, "folder-v1:%d:%s", len(entry), entry)
	for _, name := range names {
		body := f[name]
		if int64(len(body)) > m.limits.MaxFileBytes {
			return nil, "", ErrTooLarge
		}
		if !utf8.ValidString(body) {
			return nil, "", errors.New("afvfs: invalid UTF-8 content")
		}
		if err := m.WriteFile(ctx, "/"+name, []byte(body)); err != nil {
			return nil, "", err
		}
		fmt.Fprintf(h, "%d:%s%d:%s", len(name), name, len(body), body)
	}
	return m, hex.EncodeToString(h.Sum(nil)), nil
}
