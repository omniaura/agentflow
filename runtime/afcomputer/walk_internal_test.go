package afcomputer

import (
	"context"
	"os"
	"path/filepath"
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
