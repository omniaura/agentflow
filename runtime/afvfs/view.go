package afvfs

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// View is a scoped window on a shared workspace, such as one subagent
// task's: relative paths resolve in Dir, writes outside Dir are refused,
// and paths under a Private prefix are hidden unless they are in Dir or
// listed in Readable. Errors for refused paths match fs.ErrPermission.
type View struct {
	FS FS
	// Dir is the writable folder, such as /tasks/3. Relative paths resolve
	// in it.
	Dir string
	// Readable are extra files or directories the view may read but not
	// write, such as a task's declared inputs.
	Readable []string
	// Private are prefixes hidden from the view, such as /tasks for the
	// folders of sibling tasks.
	Private []string
}

// Resolve returns the clean absolute path name stands for in the view:
// relative paths are in Dir.
func (v *View) Resolve(name string) (string, error) { return v.resolve("resolve", name) }

func (v *View) resolve(op, name string) (string, error) {
	limit := maxPathBytes(v.FS)
	p, err := clean(name, limit)
	if err != nil {
		return "", &fs.PathError{Op: op, Path: name, Err: err}
	}
	if !strings.HasPrefix(name, "/") && v.Dir != "" {
		if p, err = clean(path.Join(v.Dir, p), limit); err != nil {
			return "", &fs.PathError{Op: op, Path: name, Err: err}
		}
	}
	return p, nil
}

// maxPathBytes is the path limit of fsys: its Limits' MaxPathBytes when it
// has Limits, such as a Memory, that of the FS under a View, and
// DefaultMaxPathBytes otherwise.
func maxPathBytes(fsys FS) int {
	for {
		switch f := fsys.(type) {
		case interface{ Limits() Limits }:
			return f.Limits().withDefaults().MaxPathBytes
		case *View:
			fsys = f.FS
		default:
			return DefaultMaxPathBytes
		}
	}
}

func (v *View) readable(p string) bool {
	if v.Dir != "" && Within(p, v.Dir) {
		return true
	}
	for _, r := range v.Readable {
		if Within(p, r) {
			return true
		}
	}
	for _, pr := range v.Private {
		if Within(p, pr) {
			return false
		}
	}
	return true
}

// listable reports whether a directory may be listed: it is readable, or
// an ancestor of the view's own folder or a readable path.
func (v *View) listable(p string) bool {
	if v.readable(p) {
		return true
	}
	for _, r := range append([]string{v.Dir}, v.Readable...) {
		if r != "" && Within(strings.TrimSuffix(r, "/"), p) {
			return true
		}
	}
	return false
}

func (v *View) deny(op, p, why string) error {
	return &fs.PathError{Op: op, Path: p, Err: fmt.Errorf("%w: %s", fs.ErrPermission, why)}
}

func (v *View) ReadFile(ctx context.Context, name string) ([]byte, error) {
	p, err := v.resolve("read", name)
	if err != nil {
		return nil, err
	}
	if !v.readable(p) {
		return nil, v.deny("read", p, "another task's folder; declare it as an input to read it")
	}
	return v.FS.ReadFile(ctx, p)
}

func (v *View) WriteFile(ctx context.Context, name string, data []byte) error {
	p, err := v.resolve("write", name)
	if err != nil {
		return err
	}
	if v.Dir != "" && !Within(p, v.Dir) {
		return v.deny("write", p, "write only under "+strings.TrimSuffix(v.Dir, "/")+"/")
	}
	return v.FS.WriteFile(ctx, p, data)
}

func (v *View) ReadDir(ctx context.Context, name string) ([]Info, error) {
	p, err := v.resolve("readdir", name)
	if err != nil {
		return nil, err
	}
	if !v.listable(p) {
		return nil, v.deny("readdir", p, "another task's folder; declare it as an input to read it")
	}
	entries, err := v.FS.ReadDir(ctx, p)
	if err != nil {
		return nil, err
	}
	out := entries[:0:0]
	for _, e := range entries {
		if v.readable(e.Path) || (e.Dir && v.listable(e.Path)) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (v *View) Stat(ctx context.Context, name string) (Info, error) {
	p, err := v.resolve("stat", name)
	if err != nil {
		return Info{}, err
	}
	if !v.listable(p) {
		return Info{}, v.deny("stat", p, "another task's folder; declare it as an input to read it")
	}
	return v.FS.Stat(ctx, p)
}
