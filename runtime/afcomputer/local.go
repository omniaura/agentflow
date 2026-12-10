package afcomputer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/omniaura/agentflow/runtime/afvfs"
)

// LocalOptions configure a Local computer. Zero fields take the defaults.
type LocalOptions struct {
	// Env are environment variables commands get besides the allowlisted
	// PATH, HOME and LANG of this process. No other variable of this
	// process reaches them.
	Env map[string]string
	// MaxExecTimeout caps a command's timeout; default 10 minutes.
	MaxExecTimeout time.Duration
	// MaxOutputBytes caps each of a command's stdout and stderr; default
	// MaxOutputBytes.
	MaxOutputBytes int
	// MaxFileBytes caps a file read or written through the file system;
	// default 16 MiB.
	MaxFileBytes int64
}

// Defaults of a Local computer.
const (
	DefaultMaxExecTimeout = 10 * time.Minute
	DefaultLocalFileBytes = 16 << 20
)

// LocalComputer is a real directory as a Computer and Shell; see Local.
type LocalComputer struct {
	dir      string
	root     *os.Root
	rootInfo fs.FileInfo
	opts     LocalOptions
	// shell is bash, or sh when bash isn't installed.
	shell string
}

// Local returns the directory root as a computer. Its file system is
// jailed to root: paths climbing with "..", and symbolic links that lead
// out of root or are absolute, are refused (os.Root). Its shell runs
// commands with bash -lc (or sh -c) in a directory under root, in their
// own process group, killed whole on timeout, with an environment of PATH,
// HOME and LANG plus opts.Env and the request's Env.
//
// Killing every process a command started relies on process groups, on
// Unix. Elsewhere only the shell is killed, through its process handle,
// and a process it started may outlive the timeout.
//
// The jail covers the file tools and the commands' working directory, not
// what a command does: it runs as this process's user and can reach
// anything that user can. Give a Local computer to a model only on a
// machine or container you would give it a shell on.
func Local(root string, opts LocalOptions) (Computer, error) {
	dir, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if opts.MaxExecTimeout <= 0 {
		opts.MaxExecTimeout = DefaultMaxExecTimeout
	}
	if opts.MaxOutputBytes <= 0 {
		opts.MaxOutputBytes = MaxOutputBytes
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = DefaultLocalFileBytes
	}
	// ReadFile reads one byte past the limit to tell a file grew.
	opts.MaxFileBytes = min(opts.MaxFileBytes, math.MaxInt64-1)
	shell := "bash"
	if _, err := exec.LookPath("bash"); err != nil {
		shell = "sh"
	}
	info, err := r.Stat(".")
	if err != nil {
		r.Close()
		return nil, err
	}
	return &LocalComputer{dir: dir, root: r, rootInfo: info, opts: opts, shell: shell}, nil
}

// Dir returns the computer's root directory on the host.
func (l *LocalComputer) Dir() string { return l.dir }

// Close releases the root directory.
func (l *LocalComputer) Close() error { return l.root.Close() }

// rel returns name as a clean absolute path, and as a path relative to the
// root for os.Root ("." for the root).
func (l *LocalComputer) rel(op, name string) (string, string, error) {
	p, err := afvfs.Clean(name)
	if err != nil {
		return "", "", &fs.PathError{Op: op, Path: name, Err: err}
	}
	if p == "/" {
		return p, ".", nil
	}
	return p, p[1:], nil
}

func (l *LocalComputer) ReadFile(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, rel, err := l.rel("read", name)
	if err != nil {
		return nil, err
	}
	f, st, err := l.open("read", p, rel, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st.IsDir() {
		return nil, &fs.PathError{Op: "read", Path: p, Err: afvfs.ErrIsDir}
	}
	if !st.Mode().IsRegular() {
		return nil, &fs.PathError{Op: "read", Path: p, Err: ErrNotRegular}
	}
	if st.Size() > l.opts.MaxFileBytes {
		return nil, &fs.PathError{Op: "read", Path: p, Err: fmt.Errorf("%w: %d bytes, the limit is %d", afvfs.ErrTooLarge, st.Size(), l.opts.MaxFileBytes)}
	}
	b, err := io.ReadAll(io.LimitReader(f, l.opts.MaxFileBytes+1))
	if err != nil {
		return nil, l.pathErr("read", p, err)
	}
	if int64(len(b)) > l.opts.MaxFileBytes {
		return nil, &fs.PathError{Op: "read", Path: p, Err: fmt.Errorf("%w: the limit is %d bytes", afvfs.ErrTooLarge, l.opts.MaxFileBytes)}
	}
	return b, nil
}

func (l *LocalComputer) WriteFile(ctx context.Context, name string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, rel, err := l.rel("write", name)
	if err != nil {
		return err
	}
	if p == "/" {
		return &fs.PathError{Op: "write", Path: p, Err: afvfs.ErrIsDir}
	}
	if int64(len(data)) > l.opts.MaxFileBytes {
		return &fs.PathError{Op: "write", Path: p, Err: fmt.Errorf("%w: %d bytes, the limit is %d", afvfs.ErrTooLarge, len(data), l.opts.MaxFileBytes)}
	}
	if dir := path.Dir(rel); dir != "." {
		if err := l.root.MkdirAll(dir, 0o755); err != nil {
			return l.pathErr("write", p, err)
		}
	}
	if st, err := l.root.Stat(rel); err == nil && st.IsDir() {
		return &fs.PathError{Op: "write", Path: p, Err: afvfs.ErrIsDir}
	}
	perm := fs.FileMode(0o644)
	replacing := false
	st, err := l.root.Lstat(rel)
	if err == nil && st.Mode()&fs.ModeSymlink != 0 {
		// Replace the file the link leads to, inside the root, keeping the
		// link. A dangling link has no content to lose: write through it.
		host, lerr := filepath.EvalSymlinks(filepath.Join(l.dir, filepath.FromSlash(rel)))
		if lerr != nil {
			return l.writeInPlace(p, rel, data)
		}
		r, rerr := filepath.Rel(l.dir, host)
		if rerr != nil || !filepath.IsLocal(r) {
			return &fs.PathError{Op: "write", Path: p, Err: fs.ErrPermission}
		}
		rel = filepath.ToSlash(r)
		st, err = l.root.Lstat(rel)
	}
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return l.pathErr("write", p, err)
	case err == nil && !st.Mode().IsRegular():
		return &fs.PathError{Op: "write", Path: p, Err: ErrNotRegular}
	case err == nil:
		// Only a file this process may write is replaced, as an in-place
		// write would require; the replacement keeps its mode (not its
		// owner, which only the file's owner keeps).
		t, _, oerr := l.open("write", p, rel, os.O_WRONLY)
		if oerr != nil {
			return oerr
		}
		t.Close()
		perm = st.Mode().Perm()
		replacing = true
	}
	// Write a temporary file beside it and rename it over the file, so a
	// write that fails leaves the old content as it was.
	var f *os.File
	var tmp string
	for try := 0; ; try++ {
		tmp = path.Join(path.Dir(rel), fmt.Sprintf(".%s.af-%016x.tmp", path.Base(rel), rand.Uint64()))
		f, err = l.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if errors.Is(err, fs.ErrExist) && try < 100 {
			continue // A stale one, left by a crash: pick another name.
		}
		if err != nil {
			return l.pathErr("write", p, err)
		}
		break
	}
	done := false
	defer func() {
		if !done {
			f.Close()
			l.root.Remove(tmp)
		}
	}()
	// A replacement keeps the old file's exact mode, which the umask
	// applied at create may have narrowed; a new file keeps the umask.
	if replacing {
		if err := f.Chmod(perm); err != nil {
			return l.pathErr("write", p, err)
		}
	}
	if err := writeData(f, data); err != nil {
		return l.pathErr("write", p, err)
	}
	if err := f.Sync(); err != nil {
		return l.pathErr("write", p, err)
	}
	if err := f.Close(); err != nil {
		return l.pathErr("write", p, err)
	}
	if err := l.root.Rename(tmp, rel); err != nil {
		return l.pathErr("write", p, err)
	}
	done = true
	return nil
}

// writeData writes data to f; tests make it fail.
var writeData = func(f *os.File, data []byte) error {
	_, err := f.Write(data)
	return err
}

// writeInPlace writes data over the file rel names, through a dangling
// link.
func (l *LocalComputer) writeInPlace(p, rel string, data []byte) error {
	f, st, err := l.open("write", p, rel, os.O_WRONLY|os.O_CREATE)
	if err != nil {
		return err
	}
	defer f.Close()
	if !st.Mode().IsRegular() {
		return &fs.PathError{Op: "write", Path: p, Err: ErrNotRegular}
	}
	if err := f.Truncate(0); err != nil {
		return l.pathErr("write", p, err)
	}
	if err := writeData(f, data); err != nil {
		return l.pathErr("write", p, err)
	}
	if err := f.Close(); err != nil {
		return l.pathErr("write", p, err)
	}
	return nil
}

// open opens rel without blocking on a FIFO or device, so the caller can
// refuse anything but a regular file or directory, and stats it.
func (l *LocalComputer) open(op, p, rel string, flag int) (*os.File, fs.FileInfo, error) {
	f, err := l.root.OpenFile(rel, flag|openNonblock, 0o644)
	if err != nil {
		return nil, nil, l.pathErr(op, p, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, l.pathErr(op, p, err)
	}
	return f, st, nil
}

func (l *LocalComputer) ReadDir(ctx context.Context, name string) ([]afvfs.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, rel, err := l.rel("readdir", name)
	if err != nil {
		return nil, err
	}
	f, st, err := l.open("readdir", p, rel, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if !st.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: p, Err: afvfs.ErrNotDir}
	}
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, l.pathErr("readdir", p, err)
	}
	out := make([]afvfs.Info, 0, len(entries))
	for _, e := range entries {
		cp := path.Join(p, e.Name())
		info := afvfs.Info{Path: cp}
		if e.Type()&fs.ModeSymlink != 0 {
			// Follow it inside the root; one that leads out is listed as
			// an empty file, which reading refuses.
			if st, err := l.root.Stat(cp[1:]); err == nil {
				info.Dir, info.Size = st.IsDir(), st.Size()
			}
		} else if e.IsDir() {
			info.Dir = true
		} else if fi, err := e.Info(); err == nil {
			info.Size = fi.Size()
		}
		if info.Dir {
			info.Size = 0
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (l *LocalComputer) Stat(ctx context.Context, name string) (afvfs.Info, error) {
	if err := ctx.Err(); err != nil {
		return afvfs.Info{}, err
	}
	p, rel, err := l.rel("stat", name)
	if err != nil {
		return afvfs.Info{}, err
	}
	st, err := l.root.Stat(rel)
	if err != nil {
		return afvfs.Info{}, l.pathErr("stat", p, err)
	}
	if st.IsDir() {
		return afvfs.Info{Path: p, Dir: true}, nil
	}
	return afvfs.Info{Path: p, Size: st.Size()}, nil
}

// DirID returns the directory name resolves to on the host, the same for
// every path naming it.
func (l *LocalComputer) DirID(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p, rel, err := l.rel("dirid", name)
	if err != nil {
		return "", err
	}
	afterDirIDStat()
	// Identify the directory through the jailed root, by the file it is,
	// where the platform says: never by a path that may lead elsewhere.
	f, st, err := l.open("dirid", p, rel, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	f.Close()
	if id, ok := fileID(st); ok {
		return id, nil
	}
	id, err := filepath.EvalSymlinks(filepath.Join(l.dir, filepath.FromSlash(rel)))
	if err != nil {
		return "", l.pathErr("dirid", p, err)
	}
	// A link swapped since the Stat may lead out: never name a directory
	// outside the root.
	if r, err := filepath.Rel(l.dir, id); err != nil || !filepath.IsLocal(r) && r != "." {
		return "", &fs.PathError{Op: "dirid", Path: p, Err: fs.ErrPermission}
	}
	return id, nil
}

// afterDirIDStat runs between DirID's check and its resolution; tests use
// it to swap a link in that window.
var afterDirIDStat = func() {}

// pathErr reports err on the computer's path p rather than the host's.
func (l *LocalComputer) pathErr(op, p string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return &fs.PathError{Op: op, Path: p, Err: pe.Err}
	}
	return &fs.PathError{Op: op, Path: p, Err: err}
}

// Exec runs req.Command with bash -lc (or sh -c) in req.Dir. A command
// past its timeout is killed with every process in its group.
func (l *LocalComputer) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	p, rel, err := l.rel("exec", req.Dir)
	if err != nil {
		return ExecResult{}, err
	}
	st, err := l.root.Stat(rel)
	if err != nil {
		return ExecResult{}, l.pathErr("exec", p, err)
	}
	if !st.IsDir() {
		return ExecResult{}, &fs.PathError{Op: "exec", Path: p, Err: afvfs.ErrNotDir}
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultExecTimeout
	}
	timeout = min(timeout, l.opts.MaxExecTimeout)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The root may have been moved since Local opened it: run commands
	// only where the file tools work.
	if here, err := os.Stat(l.dir); err != nil || !os.SameFile(here, l.rootInfo) {
		return ExecResult{}, &fs.PathError{Op: "exec", Path: l.dir, Err: errors.New("the computer's root directory was moved or replaced")}
	}
	args := []string{"--noprofile", "--norc", "-c", req.Command}
	if l.shell == "sh" {
		args = []string{"-c", req.Command}
	}
	cmd := exec.CommandContext(runCtx, l.shell, args...)
	cmd.Dir = filepath.Join(l.dir, filepath.FromSlash(rel))
	cmd.Env = l.env(req.Env)
	cmd.Stdin = nil
	setProcessGroup(cmd)
	// killed: the deadline's kill reached a running process.
	var killed atomic.Bool
	cmd.Cancel = func() error {
		err := killProcessGroup(cmd)
		killed.Store(err == nil)
		return err
	}
	// A background process that keeps the pipes open doesn't hold the
	// result past this.
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr tailBuffer
	stdout.max, stderr.max = l.opts.MaxOutputBytes, l.opts.MaxOutputBytes
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	start := time.Now()
	err = cmd.Run()
	res := ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), StdoutCut: stdout.cut(), StderrCut: stderr.cut(), Duration: time.Since(start)}
	// Kill what the command left running in its group.
	_ = killProcessGroup(cmd)
	if err != nil && ctx.Err() != nil {
		return res, ctx.Err()
	}
	deadline := runCtx.Err() != nil && killed.Load()
	if res.ExitCode, res.TimedOut, err = outcome(err, deadline, cmd.ProcessState, runtime.GOOS); err != nil {
		return res, err
	}
	return res, nil
}

// outcome classifies how a command run ended: its exit code, whether the
// deadline's kill ended it (deadline: the kill reached a running
// process), or an error when it didn't run.
func outcome(err error, deadline bool, state *os.ProcessState, goos string) (int, bool, error) {
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		// It finished as the deadline passed: not timed out.
		return 0, false, nil
	case errors.As(err, &exitErr):
		// A shell that exited by itself, even while what it left behind
		// was killed at the deadline, has its own exit code; one the
		// deadline killed has none (-1).
		code := exitErr.ExitCode()
		if code < 0 {
			return -1, deadline, nil
		}
		if deadline && goos == "windows" {
			// A killed Windows process exits 1, not by a signal: the
			// deadline's kill is all there is to go on.
			return -1, true, nil
		}
		return code, false, nil
	case deadline:
		// Killed at the deadline, even if what it started then held the
		// pipes past WaitDelay (only the shell is killed on Windows).
		return -1, true, nil
	case errors.Is(err, exec.ErrWaitDelay):
		// The shell exited by itself; only a process it left behind held
		// the pipes: its exit code stands.
		return state.ExitCode(), false, nil
	}
	return 0, false, err
}

// env is the allowlisted environment of a command.
func (l *LocalComputer) env(extra map[string]string) []string {
	vars := map[string]string{}
	for _, k := range envAllowlist(runtime.GOOS) {
		if v, ok := os.LookupEnv(k); ok {
			vars[k] = v
		}
	}
	// HOME is the root, not the host user's, unless LocalOptions.Env sets
	// it: tools that read ~/ config read the computer's.
	vars["HOME"] = l.dir
	for k, v := range l.opts.Env {
		vars[k] = v
	}
	for k, v := range extra {
		vars[k] = v
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k + "=" + vars[k]
	}
	return out
}

// envAllowlist names the variables of this process a command gets: PATH
// and LANG, and on Windows those its programs need to find the system and
// a temp folder.
func envAllowlist(goos string) []string {
	keys := []string{"PATH", "LANG"}
	if goos == "windows" {
		keys = append(keys, "SystemRoot", "SystemDrive", "ComSpec", "PATHEXT", "TEMP", "TMP", "USERPROFILE", "APPDATA", "LOCALAPPDATA")
	}
	return keys
}

// tailBuffer keeps the last max bytes written to it, and counts them all.
type tailBuffer struct {
	mu    sync.Mutex
	max   int
	buf   bytes.Buffer
	total int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.total += len(p)
	t.buf.Write(p)
	// Trim once the buffer holds twice the cap, to amortize the copy.
	if t.buf.Len()-t.max > t.max {
		// Keep a rune's worth more than max, so String can start the tail
		// on a rune boundary.
		b := t.buf.Bytes()
		keep := append([]byte(nil), b[max(0, len(b)-t.max-utf8.UTFMax):]...)
		t.buf.Reset()
		t.buf.Write(keep)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return tailOf(t.buf.String(), t.max)
}

// cut is how many bytes String leaves out.
func (t *tailBuffer) cut() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.total - len(tailOf(t.buf.String(), t.max))
}

var _ Shell = (*LocalComputer)(nil)
