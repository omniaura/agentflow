package afcomputer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/runtime/afvfs"
)

// newLocalInternal is a Local computer on a new temporary directory.
func newLocalInternal(t *testing.T) (*LocalComputer, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := Local(dir, LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.(*LocalComputer).Close() })
	return c.(*LocalComputer), dir
}

func TestWalkLimitIsReported(t *testing.T) {
	old := walkLimit
	walkLimit = 3
	defer func() { walkLimit = old }()
	c := Virtual(afvfs.Limits{})
	ctx := WithComputer(context.Background(), c)
	for _, name := range []string{"/a.txt", "/b.txt", "/c.txt", "/d.txt", "/e.go"} {
		if err := c.WriteFile(ctx, name, []byte("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := GrepTool(ctx, "needle", "/", "", false); err != nil || !strings.Contains(out, "No matches in the first 3 files; the search stopped there") {
		t.Errorf("grep past the walk limit = %q, %v", out, err)
	}
	if out, err := GlobTool(ctx, "*.go", "/"); err != nil || !strings.Contains(out, "No files match in the first 3 files; the search stopped there") {
		t.Errorf("glob past the walk limit = %q, %v", out, err)
	}
}

func TestEnvAllowlist(t *testing.T) {
	win := envAllowlist("windows")
	for _, k := range []string{"PATH", "TEMP", "TMP", "SystemRoot", "ComSpec", "PATHEXT", "USERPROFILE"} {
		if !slices.Contains(win, k) {
			t.Errorf("the Windows allowlist lacks %s: %v", k, win)
		}
	}
	if unix := envAllowlist("linux"); slices.Contains(unix, "TEMP") || !slices.Contains(unix, "PATH") {
		t.Errorf("the Unix allowlist = %v", unix)
	}
}

// TestDirIDRefusesASwappedLink: a link swapped to lead out of the root
// between DirID's check and its resolution is refused.
func TestDirIDRefusesASwappedLink(t *testing.T) {
	c, dir := newLocalInternal(t)
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("in", link); err != nil {
		t.Fatal(err)
	}
	old := afterDirIDStat
	afterDirIDStat = func() {
		os.Remove(link)
		os.Symlink(outside, link)
	}
	defer func() { afterDirIDStat = old }()
	id, err := c.DirID(context.Background(), "/link")
	if err == nil {
		t.Fatalf("DirID = %q, outside the root", id)
	}
}

// TestFailedWriteKeepsTheFile: a write that fails partway leaves the
// file's old content, and no temporary file.
func TestFailedWriteKeepsTheFile(t *testing.T) {
	c, dir := newLocalInternal(t)
	ctx := context.Background()
	if err := c.WriteFile(ctx, "/f.txt", []byte("original")); err != nil {
		t.Fatal(err)
	}
	old := writeData
	writeData = func(f *os.File, data []byte) error {
		f.Write(data[:1])
		return errors.New("no space left on device")
	}
	defer func() { writeData = old }()
	if err := c.WriteFile(ctx, "/f.txt", []byte("replacement")); err == nil {
		t.Fatal("the failing write succeeded")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "f.txt")); err != nil || string(b) != "original" {
		t.Fatalf("after a failed write the file is %q, %v", b, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("a temporary file was left: %v", entries)
	}
}

func TestTailBufferKeepsRuneBoundary(t *testing.T) {
	b := &tailBuffer{max: 5}
	b.Write([]byte("界界界界")) // 12 bytes
	if got, cut := b.String(), b.cut(); got != "界" || cut != 9 {
		t.Fatalf("tail = %q, cut %d; want \"界\", 9", got, cut)
	}
}

// TestWalkDirBudget: links that lead to the same directories many ways
// stop the walk at the directory budget, which grep and glob report.
func TestWalkDirBudget(t *testing.T) {
	c, dir := newLocalInternal(t)
	cur := dir
	for range 4 {
		next := filepath.Join(cur, "d")
		if err := os.Mkdir(next, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, alias := range []string{"a1", "a2", "a3"} {
			if err := os.Symlink("d", filepath.Join(cur, alias)); err != nil {
				t.Fatal(err)
			}
		}
		cur = next
	}
	old := walkDirLimit
	walkDirLimit = 50
	defer func() { walkDirLimit = old }()
	ctx := WithComputer(context.Background(), c)
	out, err := GlobTool(ctx, "**/*.go", "/")
	if err != nil || !strings.Contains(out, "No files match in the first 50 directories; the search stopped there") {
		t.Fatalf("glob over many aliases = %q, %v", out, err)
	}
}

// TestWriteKeepsPermissions: a file this process may not write is not
// replaced, and a replaced file keeps its mode.
func TestWriteKeepsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix modes and a user that file modes bind")
	}
	c, dir := newLocalInternal(t)
	ctx := context.Background()
	ro := filepath.Join(dir, "ro.txt")
	if err := os.WriteFile(ro, []byte("locked"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(ctx, "/ro.txt", []byte("changed")); err == nil {
		t.Error("WriteFile replaced a read-only file")
	}
	if b, _ := os.ReadFile(ro); string(b) != "locked" {
		t.Errorf("read-only file is now %q", b)
	}
	rw := filepath.Join(dir, "rw.txt")
	if err := os.WriteFile(rw, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rw, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(ctx, "/rw.txt", []byte("y")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(rw); st.Mode().Perm() != 0o666 {
		t.Errorf("mode after a write = %v, want 0666", st.Mode().Perm())
	}
}

// TestFailedWriteThroughALinkKeepsTheTarget: writing through a link
// replaces its target atomically and keeps the link.
func TestFailedWriteThroughALinkKeepsTheTarget(t *testing.T) {
	c, dir := newLocalInternal(t)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	old := writeData
	writeData = func(f *os.File, data []byte) error { f.Write(data[:1]); return errors.New("disk full") }
	if err := c.WriteFile(ctx, "/link.txt", []byte("replacement")); err == nil {
		t.Fatal("the failing write succeeded")
	}
	writeData = old
	if b, _ := os.ReadFile(filepath.Join(dir, "real.txt")); string(b) != "original" {
		t.Fatalf("after a failed write through a link the target is %q", b)
	}
	if err := c.WriteFile(ctx, "/link.txt", []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "real.txt")); string(b) != "new" {
		t.Fatalf("target = %q", b)
	}
	if st, err := os.Lstat(filepath.Join(dir, "link.txt")); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v, %v", st, err)
	}
}
