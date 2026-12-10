// Package afcomputer is the machine a coding agent works on: a file system
// and, optionally, a shell. Agents declared with .computer get a Computer
// field, and the built-in coding tools (read, write, edit, bash, ls, grep
// and glob) run on it through the funcs of this package.
//
// Computer is an afvfs.FS: paths are absolute, slash-separated and clean
// under the computer's root. Shell is the optional capability to run
// commands; bash is offered to the model only when the Computer has it.
// Virtual is an in-memory computer without a shell, and Local a real
// directory with bash. Hosts implement Computer, and Shell, over their own
// sandboxes, and check them with the conformance package.
//
// The package depends only on afvfs and the standard library, so generated
// code can import it and af eject can copy it.
package afcomputer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/omniaura/agentflow/runtime/afvfs"
)

// Computer is a machine an agent codes on: a file system and, optionally,
// a shell (Shell). Paths are absolute and clean under the computer's root,
// as afvfs.Clean makes them; relative paths are taken from the root.
type Computer interface {
	afvfs.FS
}

// Shell is the optional capability to run commands. bash is offered only
// when the Computer implements it.
type Shell interface {
	Exec(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// ExecRequest is a command to run.
type ExecRequest struct {
	// Command runs with bash -c (or sh -c) in Dir. Local runs a
	// non-login, non-interactive bash (--noprofile --norc), so no profile
	// of the host's adds to its environment.
	Command string
	// Dir is absolute and clean; "" means the root.
	Dir string
	// Timeout bounds the run; 0 means DefaultExecTimeout. The host may cap
	// it.
	Timeout time.Duration
	// Env adds environment variables.
	Env map[string]string
}

// ExecResult is a finished command. A non-zero ExitCode is a result, not
// an error: Exec errors only when the command could not run.
type ExecResult struct {
	// Stdout and Stderr are the tails of the command's output, each at
	// most MaxOutputBytes (or the host's cap), and StdoutCut and StderrCut
	// how many bytes were cut before them. The counts travel apart from
	// the text, so nothing a command prints is taken for a truncation
	// note; FormatExecResult writes the note. A Shell fills both pairs
	// with CutOutput.
	Stdout, Stderr       string
	StdoutCut, StderrCut int
	ExitCode             int
	// TimedOut reports that the command ran past its timeout and was
	// killed, with every process it started.
	TimedOut bool
	Duration time.Duration
}

// Defaults of a command run.
const (
	// DefaultExecTimeout is the timeout of a command that sets none.
	DefaultExecTimeout = 120 * time.Second
	// MaxOutputBytes caps each of a command's stdout and stderr.
	MaxOutputBytes = 32 << 10
)

// ErrNoComputer means a coding tool ran without a computer in its context.
var ErrNoComputer = errors.New("there is no computer in this run")

// ErrNotRegular means a file operation on something that is neither a
// regular file nor a directory, such as a FIFO or a device.
var ErrNotRegular = errors.New("not a regular file")

// ErrNoShell means bash ran on a computer that has no shell.
var ErrNoShell = errors.New("this computer has no shell; bash is not available")

// Virtual returns an in-memory computer bounded by limits (zero fields
// take afvfs's defaults). It has no shell.
func Virtual(limits afvfs.Limits) Computer {
	return &virtual{afvfs.NewMemory(limits)}
}

// IsVirtual reports whether c is a Virtual computer: in memory, with
// nothing of the host's.
func IsVirtual(c Computer) bool {
	_, ok := c.(*virtual)
	return ok
}

// virtual hides the Memory's other methods, so a Virtual is only a
// Computer.
type virtual struct{ *afvfs.Memory }

// DirIdentifier is implemented by a computer whose directories can be
// reached by more than one path, such as through symbolic links: DirID
// returns the same key for every path naming one directory. grep and glob
// use it to walk each directory once, so a link back up the tree is not a
// loop. Local implements it.
type DirIdentifier interface {
	DirID(ctx context.Context, name string) (string, error)
}

type computerKey struct{}

// WithComputer returns ctx carrying c, for the coding tools of a run and
// the host tools that work on the same machine. Generated agents call it
// at the start of a run; their subagents with .computer use it when the
// host leaves their own Computer nil. Under RecordComputer, the first
// computer set is recorded.
func WithComputer(ctx context.Context, c Computer) context.Context {
	if r, _ := ctx.Value(recordKey{}).(*recorder); r != nil {
		r.mu.Lock()
		if r.c == nil {
			r.c = c
		}
		r.mu.Unlock()
	}
	return context.WithValue(ctx, computerKey{}, c)
}

type recordKey struct{}

type recorder struct {
	mu sync.Mutex
	c  Computer
}

// RecordComputer returns ctx, under which the first WithComputer is
// recorded, and a func returning that computer, or nil. afagent uses it
// to keep the computer a subagent task ran on, its own virtual one
// included, for resuming the task on it.
func RecordComputer(ctx context.Context) (context.Context, func() Computer) {
	r := &recorder{}
	return context.WithValue(ctx, recordKey{}, r), func() Computer {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.c
	}
}

// FromContext returns the computer of ctx, or nil.
func FromContext(ctx context.Context) Computer {
	c, _ := ctx.Value(computerKey{}).(Computer)
	return c
}

// HasShell reports whether c can run commands.
func HasShell(c Computer) bool {
	_, ok := c.(Shell)
	return ok
}

// Allow wraps an agent's Allow func so the built-in bash tool is offered
// only when c has a shell. Other tools are left to allow, which may be
// nil to allow them all.
func Allow(c Computer, allow func(context.Context, string) bool) func(context.Context, string) bool {
	shell := HasShell(c)
	return func(ctx context.Context, name string) bool {
		if name == "bash" && !shell {
			return false
		}
		return allow == nil || allow(ctx, name)
	}
}

// CutOutput is how a Shell fills ExecResult: the last max bytes of s (at
// a UTF-8 boundary; MaxOutputBytes when max is 0 or less), and how many
// bytes it cut before them, for StdoutCut or StderrCut.
func CutOutput(s string, max int) (tail string, cut int) {
	if max <= 0 {
		max = MaxOutputBytes
	}
	kept := s
	if len(s) > max {
		kept = tailOf(s, max)
	}
	return kept, len(s) - len(kept)
}

// CapOutput returns s cut to its last max bytes, at a UTF-8 boundary,
// after a line saying how many bytes were cut. max of 0 or less means
// MaxOutputBytes. It is for display: a Shell fills ExecResult with
// CutOutput, keeping the count apart from the text.
func CapOutput(s string, max int) string {
	if max <= 0 {
		max = MaxOutputBytes
	}
	return capAfter(s, 0, max)
}

// capAfter is CapOutput for s, the tail left after cut bytes were already
// cut from the front: its note counts both cuts.
func capAfter(s string, cut, max int) string {
	if max <= 0 {
		max = MaxOutputBytes
	}
	kept := s
	if len(s) > max {
		kept = tailOf(s, max)
	}
	total := cut + len(s)
	if n := total - len(kept); n > 0 {
		return truncNote(n, total) + kept
	}
	return kept
}

func truncNote(cut, total int) string {
	return fmt.Sprintf("[output truncated: the first %d of %d bytes were cut; the last bytes follow]\n", cut, total)
}

// tail returns the last n bytes of s, starting at a rune boundary.
func tailOf(s string, n int) string {
	if n >= len(s) {
		return s
	}
	i := len(s) - n
	for i < len(s) && i > 0 && s[i]&0xC0 == 0x80 {
		i++
	}
	return s[i:]
}
