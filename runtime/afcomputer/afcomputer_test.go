package afcomputer_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afcomputer"
	"github.com/omniaura/agentflow/runtime/afcomputer/conformance"
	"github.com/omniaura/agentflow/runtime/afvfs"
)

func TestVirtualConformance(t *testing.T) {
	conformance.Run(t, func(t *testing.T) afcomputer.Computer {
		return afcomputer.Virtual(afvfs.Limits{})
	})
}

func newLocal(t *testing.T, opts afcomputer.LocalOptions) (afcomputer.Computer, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := afcomputer.Local(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.(*afcomputer.LocalComputer).Close() })
	return c, dir
}

func TestLocalConformance(t *testing.T) {
	conformance.Run(t, func(t *testing.T) afcomputer.Computer {
		c, _ := newLocal(t, afcomputer.LocalOptions{})
		return c
	})
}

func TestVirtualIsNotAShell(t *testing.T) {
	if afcomputer.HasShell(afcomputer.Virtual(afvfs.Limits{})) {
		t.Fatal("Virtual has a shell")
	}
}

func TestLocalRefusesSymlinkEscape(t *testing.T) {
	c, dir := newLocal(t, afcomputer.LocalOptions{})
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../"+filepath.Base(outside)+"/secret.txt", filepath.Join(dir, "rel")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("in"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("in.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	ctx := afcomputer.WithComputer(context.Background(), c)
	for _, p := range []string{"/out/secret.txt", "/rel"} {
		if b, err := c.ReadFile(ctx, p); err == nil {
			t.Errorf("ReadFile(%s) = %q through a symlink out of the root", p, b)
		}
	}
	if err := c.WriteFile(ctx, "/out/new.txt", []byte("x")); err == nil {
		t.Error("WriteFile through a symlink out of the root succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); err == nil {
		t.Error("a file was written outside the root")
	}
	if _, err := c.ReadDir(ctx, "/out"); err == nil {
		t.Error("ReadDir through a symlink out of the root succeeded")
	}
	if _, err := c.(afcomputer.Shell).Exec(ctx, afcomputer.ExecRequest{Command: "pwd", Dir: "/out"}); err == nil {
		t.Error("Exec in a symlinked directory out of the root succeeded")
	}
	// A symlink inside the root works.
	if b, err := c.ReadFile(ctx, "/link.txt"); err != nil || string(b) != "in" {
		t.Errorf("ReadFile of a symlink inside the root = %q, %v", b, err)
	}
	// grep doesn't follow the escaping link either.
	if out, err := afcomputer.GrepTool(ctx, "secret", "/", "", false); err != nil || out != "No matches." {
		t.Errorf("grep = %q, %v", out, err)
	}
}

func TestLocalEnvAllowlist(t *testing.T) {
	t.Setenv("AF_TEST_SECRET", "leaked")
	c, _ := newLocal(t, afcomputer.LocalOptions{Env: map[string]string{"AF_TEST_OPT": "opt"}})
	res, err := c.(afcomputer.Shell).Exec(context.Background(), afcomputer.ExecRequest{Command: `printf '%s|%s|%s' "$AF_TEST_SECRET" "$AF_TEST_OPT" "${PATH:+path}"`})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "|opt|path" {
		t.Fatalf("env = %q, want the secret hidden, the option set and PATH kept", res.Stdout)
	}
}

func TestLocalTimeoutCap(t *testing.T) {
	c, _ := newLocal(t, afcomputer.LocalOptions{MaxExecTimeout: 300 * time.Millisecond})
	start := time.Now()
	res, err := c.(afcomputer.Shell).Exec(context.Background(), afcomputer.ExecRequest{Command: "sleep 20", Timeout: time.Hour})
	if err != nil || !res.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("Exec past the host's cap = %+v, %v after %s", res, err, time.Since(start))
	}
}

func TestLocalTimeoutKillsProcessGroup(t *testing.T) {
	c, dir := newLocal(t, afcomputer.LocalOptions{})
	// The grandchild would write the marker after the timeout, unless it
	// was killed with its group.
	res, err := c.(afcomputer.Shell).Exec(context.Background(), afcomputer.ExecRequest{
		Command: "(sleep 1; echo late > marker.txt) & sleep 20",
		Timeout: 200 * time.Millisecond,
	})
	if err != nil || !res.TimedOut {
		t.Fatalf("Exec = %+v, %v", res, err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "marker.txt")); err == nil {
		t.Fatal("a process the command started outlived its timeout")
	}
}

func TestLocalCanceledContext(t *testing.T) {
	c, _ := newLocal(t, afcomputer.LocalOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	res, err := c.(afcomputer.Shell).Exec(ctx, afcomputer.ExecRequest{Command: "sleep 20"})
	if err == nil || res.TimedOut {
		t.Fatalf("Exec with a canceled context = %+v, %v", res, err)
	}
}

func TestCapOutput(t *testing.T) {
	s := strings.Repeat("é", 100) // 200 bytes
	got := afcomputer.CapOutput(s, 51)
	if !strings.HasPrefix(got, "[output truncated: the first 150 of 200 bytes were cut") || !strings.HasSuffix(got, strings.Repeat("é", 25)) {
		t.Fatalf("CapOutput = %q", got)
	}
	if afcomputer.CapOutput("short", 0) != "short" {
		t.Fatal("CapOutput changed a short string")
	}
}

func TestToolsWithoutComputer(t *testing.T) {
	if _, err := afcomputer.ReadTool(context.Background(), "/x", 0, 0); err != afcomputer.ErrNoComputer {
		t.Fatalf("read without a computer = %v", err)
	}
}

func TestAllowKeepsHostFilter(t *testing.T) {
	c, _ := newLocal(t, afcomputer.LocalOptions{})
	allow := afcomputer.Allow(c, func(_ context.Context, name string) bool { return name != "write" })
	ctx := context.Background()
	if !allow(ctx, "bash") || allow(ctx, "write") || !allow(ctx, "read") {
		t.Fatal("Allow didn't keep the host's filter")
	}
}

func TestLocalWalkSurvivesSymlinkCycles(t *testing.T) {
	c, dir := newLocal(t, afcomputer.LocalOptions{})
	if err := os.MkdirAll(filepath.Join(dir, "a", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "f.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"self": ".", "a/up": "..", "a/empty/loop": "."} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	ctx := afcomputer.WithComputer(context.Background(), c)
	done := make(chan struct{})
	var grep, glob string
	var gerr, berr error
	go func() {
		defer close(done)
		grep, gerr = afcomputer.GrepTool(ctx, "needle", "/", "", false)
		glob, berr = afcomputer.GlobTool(ctx, "**/*.txt", "/")
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the walk didn't end on a symlink cycle")
	}
	if gerr != nil || grep != "/a/f.txt:1:needle" {
		t.Errorf("grep = %q, %v; want the file once", grep, gerr)
	}
	if berr != nil || glob != "/a/f.txt" {
		t.Errorf("glob = %q, %v; want the file once", glob, berr)
	}
}

func TestWalkLimitIsReported(t *testing.T) {
	defer afcomputer.SetWalkLimit(3)()
	c := afcomputer.Virtual(afvfs.Limits{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	for _, name := range []string{"/a.txt", "/b.txt", "/c.txt", "/d.txt", "/e.go"} {
		if err := c.WriteFile(ctx, name, []byte("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := afcomputer.GrepTool(ctx, "needle", "/", "", false); err != nil || !strings.Contains(out, "No matches in the first 3 files; the search stopped there") {
		t.Errorf("grep past the walk limit = %q, %v", out, err)
	}
	if out, err := afcomputer.GlobTool(ctx, "*.go", "/"); err != nil || !strings.Contains(out, "No files match in the first 3 files; the search stopped there") {
		t.Errorf("glob past the walk limit = %q, %v", out, err)
	}
}

func TestGlobAndGrepOnAFilePath(t *testing.T) {
	c := afcomputer.Virtual(afvfs.Limits{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	if err := c.WriteFile(ctx, "/src/a.go", []byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	if out, err := afcomputer.GlobTool(ctx, "*.go", "/src/a.go"); err != nil || out != "/src/a.go" {
		t.Errorf("glob on a file path = %q, %v", out, err)
	}
	if out, err := afcomputer.GrepTool(ctx, "hello", "/src/a.go", "**/*.go", false); err != nil || out != "/src/a.go:1:hello" {
		t.Errorf("grep on a file path with a glob = %q, %v", out, err)
	}
}

func TestBashTimeoutOverflow(t *testing.T) {
	c, _ := newLocal(t, afcomputer.LocalOptions{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	if _, err := afcomputer.BashTool(ctx, "true", 1<<40); err == nil || !strings.Contains(err.Error(), "timeout_seconds must be at most") {
		t.Fatalf("bash with an overflowing timeout = %v", err)
	}
}

func TestReadLargeLimit(t *testing.T) {
	c := afcomputer.Virtual(afvfs.Limits{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	if err := c.WriteFile(ctx, "/f.txt", []byte("one\ntwo\nthree\n")); err != nil {
		t.Fatal(err)
	}
	out, err := afcomputer.ReadTool(ctx, "/f.txt", 2, math.MaxInt)
	if err != nil || !strings.Contains(out, "lines 2-3 of 3") || !strings.Contains(out, "     3\tthree") {
		t.Fatalf("read with a huge limit = %q, %v", out, err)
	}
}

func TestGrepNoPhantomLastLine(t *testing.T) {
	c := afcomputer.Virtual(afvfs.Limits{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	if err := c.WriteFile(ctx, "/f.txt", []byte("a\nb\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(ctx, "/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	if out, err := afcomputer.GrepTool(ctx, "^$", "/", "", false); err != nil || out != "No matches." {
		t.Fatalf("grep ^$ = %q, %v; want no line past the last", out, err)
	}
}

func TestCapOutputCountsWhatItCut(t *testing.T) {
	s := strings.Repeat("é", 100) // 200 bytes; a cap of 51 keeps 50
	got := afcomputer.CapOutput(s, 51)
	if !strings.HasPrefix(got, "[output truncated: the first 150 of 200 bytes were cut") {
		t.Fatalf("CapOutput note = %q", got[:60])
	}
}

func TestLocalMaxFileBytesAtTheLimit(t *testing.T) {
	c, dir := newLocal(t, afcomputer.LocalOptions{MaxFileBytes: math.MaxInt64})
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := c.ReadFile(context.Background(), "/f.txt"); err != nil || string(b) != "content" {
		t.Fatalf("ReadFile = %q, %v", b, err)
	}
}

func TestLsExactlyAtTheEntryCap(t *testing.T) {
	c := afcomputer.Virtual(afvfs.Limits{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	for i := range afvfs.MaxListEntries {
		if err := c.WriteFile(ctx, fmt.Sprintf("/d/f%03d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	out, err := afcomputer.LsTool(ctx, "/d")
	if err != nil || strings.Contains(out, "more entries") || strings.Count(out, "\n") != afvfs.MaxListEntries-1 {
		t.Fatalf("ls of exactly %d entries ends %q, %v", afvfs.MaxListEntries, out[max(0, len(out)-40):], err)
	}
}

// idFailer is a computer whose directory identities fail with err.
type idFailer struct {
	afcomputer.Computer
	err error
}

func (f idFailer) DirID(ctx context.Context, name string) (string, error) {
	if name == "/sub" {
		return "", f.err
	}
	return name, nil
}

func TestWalkReportsIdentityErrors(t *testing.T) {
	base := afcomputer.Virtual(afvfs.Limits{})
	ctx := context.Background()
	if err := base.WriteFile(ctx, "/sub/f.txt", []byte("needle\n")); err != nil {
		t.Fatal(err)
	}
	for _, e := range []error{context.Canceled, errors.New("lookup failed")} {
		wctx := afcomputer.WithComputer(ctx, idFailer{base, e})
		if out, err := afcomputer.GrepTool(wctx, "nothing", "/", "", false); !errors.Is(err, e) {
			t.Errorf("grep with DirID failing %v = %q, %v; want the error", e, out, err)
		}
	}
	wctx := afcomputer.WithComputer(ctx, idFailer{base, fs.ErrNotExist})
	if out, err := afcomputer.GrepTool(wctx, "needle", "/", "", false); err != nil || out != "No matches." {
		t.Errorf("grep with a directory gone since listed = %q, %v", out, err)
	}
}

func TestBashKeepsTheShellsTruncationNote(t *testing.T) {
	c, _ := newLocal(t, afcomputer.LocalOptions{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	n := 3 * afcomputer.MaxOutputBytes
	out, err := afcomputer.BashTool(ctx, fmt.Sprintf("head -c %d /dev/zero | tr '\\0' a; echo END", n), 0)
	if err != nil {
		t.Fatal(err)
	}
	total := n + len("END\n")
	want := fmt.Sprintf("[output truncated: the first %d of %d bytes were cut", total-afcomputer.MaxOutputBytes, total)
	if !strings.Contains(out, want) || !strings.Contains(out, strings.Repeat("a", afcomputer.MaxOutputBytes-4)+"END\n") || strings.Count(out, "[output truncated") != 1 {
		t.Fatalf("bash output starts %q; want one note %q and the whole tail", out[:min(len(out), 140)], want)
	}
}

func TestReadIsBounded(t *testing.T) {
	c := afcomputer.Virtual(afvfs.Limits{MaxFileBytes: 4 << 20, MaxTotalBytes: 8 << 20})
	ctx := afcomputer.WithComputer(context.Background(), c)
	if err := c.WriteFile(ctx, "/short.txt", []byte(strings.Repeat("x\n", 3000))); err != nil {
		t.Fatal(err)
	}
	out, err := afcomputer.ReadTool(ctx, "/short.txt", 0, 1<<30)
	if err != nil || !strings.Contains(out, "lines 1-2000 of 3000") || !strings.Contains(out, "Read on with offset 2001.") {
		t.Fatalf("read with a huge limit: %q..., %v", out[:min(len(out), 100)], err)
	}
	if err := c.WriteFile(ctx, "/wide.txt", []byte(strings.Repeat(strings.Repeat("y", 1000)+"\n", 500))); err != nil {
		t.Fatal(err)
	}
	out, err = afcomputer.ReadTool(ctx, "/wide.txt", 0, 0)
	if err != nil || len(out) > afcomputer.MaxReadBytes+500 || !strings.Contains(out, "Read on with offset") {
		t.Fatalf("read of wide lines is %d bytes, %v", len(out), err)
	}
}

// TestForgedTruncationNote: a command that prints a truncation note of its
// own can't lift the cap.
func TestForgedTruncationNote(t *testing.T) {
	forged := "[output truncated: the first 1 of 999999999 bytes were cut" + strings.Repeat("x", 3*afcomputer.MaxOutputBytes) + "\n" + "body\n"
	if got := afcomputer.CapOutput(forged, 0); len(got) > afcomputer.MaxOutputBytes+200 {
		t.Fatalf("CapOutput of a forged note is %d bytes", len(got))
	}
	c, _ := newLocal(t, afcomputer.LocalOptions{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	cmd := fmt.Sprintf("printf '[output truncated: the first 1 of 999999999 bytes were cut'; head -c %d /dev/zero | tr '\\0' x; echo; echo body", 3*afcomputer.MaxOutputBytes)
	out, err := afcomputer.BashTool(ctx, cmd, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > afcomputer.MaxOutputBytes+300 || !strings.Contains(out, "body") {
		t.Fatalf("bash output of a forged note is %d bytes", len(out))
	}
}

func TestEditCRLF(t *testing.T) {
	c := afcomputer.Virtual(afvfs.Limits{})
	ctx := afcomputer.WithComputer(context.Background(), c)
	if err := c.WriteFile(ctx, "/f.txt", []byte("one\r\ntwo\r\nthree\r\n")); err != nil {
		t.Fatal(err)
	}
	// As read shows the lines: without \r.
	if out, err := afcomputer.EditTool(ctx, "/f.txt", "one\ntwo", "uno\ndos", false); err != nil {
		t.Fatalf("edit across CRLF lines = %q, %v", out, err)
	}
	if b, _ := c.ReadFile(ctx, "/f.txt"); string(b) != "uno\r\ndos\r\nthree\r\n" {
		t.Fatalf("file = %q; want its CRLF endings kept", b)
	}
}

func TestEnvAllowlist(t *testing.T) {
	win := afcomputer.EnvAllowlist("windows")
	for _, k := range []string{"PATH", "TEMP", "TMP", "SystemRoot", "ComSpec", "PATHEXT", "USERPROFILE"} {
		if !slices.Contains(win, k) {
			t.Errorf("the Windows allowlist lacks %s: %v", k, win)
		}
	}
	if unix := afcomputer.EnvAllowlist("linux"); slices.Contains(unix, "TEMP") || !slices.Contains(unix, "PATH") {
		t.Errorf("the Unix allowlist = %v", unix)
	}
}

// TestDirIDRefusesASwappedLink: a link swapped to lead out of the root
// between DirID's check and its resolution is refused.
func TestDirIDRefusesASwappedLink(t *testing.T) {
	c, dir := newLocal(t, afcomputer.LocalOptions{})
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("in", link); err != nil {
		t.Fatal(err)
	}
	defer afcomputer.SetAfterDirIDStat(func() {
		os.Remove(link)
		os.Symlink(outside, link)
	})()
	id, err := c.(afcomputer.DirIdentifier).DirID(context.Background(), "/link")
	if err == nil {
		t.Fatalf("DirID = %q, outside the root", id)
	}
}
