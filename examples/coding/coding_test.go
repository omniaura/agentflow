// Package coding shows a coding agent: it reads, edits and tests code on
// a computer the host gives it, and asks a reviewer subagent, which shares
// that computer, to look over the change. The tests drive it with a
// scripted model, so they run without a network.
package coding

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/omniaura/agentflow/runtime/afagent"
	"github.com/omniaura/agentflow/runtime/afcomputer"
	"github.com/omniaura/agentflow/runtime/afvfs"
)

// step is one scripted model turn: the calls it makes, or its answer, and
// a check of the request it gets.
type step struct {
	calls  []afagent.ToolCall
	answer string
	check  func(t *testing.T, req afagent.Request)
}

// script is a fake model that plays its steps in order.
type script struct {
	t     *testing.T
	mu    sync.Mutex
	steps []step
	reqs  []afagent.Request
}

func (s *script) Complete(ctx context.Context, req afagent.Request) (afagent.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	if len(s.steps) == 0 {
		return afagent.Response{}, fmt.Errorf("the script has no turn %d", len(s.reqs))
	}
	st := s.steps[0]
	s.steps = s.steps[1:]
	if st.check != nil {
		st.check(s.t, req)
	}
	if st.calls != nil {
		return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, ToolCalls: st.calls}}, nil
	}
	return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Content: st.answer}}, nil
}

func call(id, name string, args any) afagent.ToolCall {
	b, _ := json.Marshal(args)
	return afagent.ToolCall{ID: id, Name: name, Arguments: string(b)}
}

// toolResult returns the content of the tool message answering id.
func toolResult(req afagent.Request, id string) (string, bool) {
	for _, m := range req.Messages {
		if m.Role == afagent.Tool && m.ToolCallID == id {
			return m.Content, m.IsError
		}
	}
	return "", false
}

func offered(req afagent.Request) []string {
	var names []string
	for _, t := range req.Tools {
		names = append(names, t.Name)
	}
	return names
}

const buggy = `#!/bin/sh
# add prints the sum of its two arguments.
add() {
	echo $(( $1 - $2 ))
}
add "$@"
`

const testScript = `#!/bin/sh
got=$(sh add.sh 2 3)
if [ "$got" != 5 ]; then
	echo "add 2 3 = $got, want 5" >&2
	exit 1
fi
echo ok
`

// TestCoderFixesBug drives the coder through read, edit and bash on a real
// directory, then has it ask the reviewer, which reads the same files.
func TestCoderFixesBug(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"add.sh": buggy, "test.sh": testScript} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	computer, err := afcomputer.Local(dir, afcomputer.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}

	reviewerModel := &script{t: t, steps: []step{
		{
			check: func(t *testing.T, req afagent.Request) {
				if got := offered(req); !slices.Equal(got, []string{"read", "grep", "glob", "ls"}) {
					t.Errorf("reviewer tools = %v", got)
				}
			},
			calls: []afagent.ToolCall{call("r1", "grep", map[string]any{"pattern": `\$1 [-+] \$2`, "glob": "*.sh"})},
		},
		{
			check: func(t *testing.T, req afagent.Request) {
				// The reviewer sees the coder's edit: they share the computer.
				if out, isErr := toolResult(req, "r1"); isErr || out != "/add.sh:4:\techo $(( $1 + $2 ))" {
					t.Errorf("reviewer grep = %q (error %v)", out, isErr)
				}
			},
			answer: "looks good",
		},
	}}
	reviewer := &ReviewerAgent{Model: reviewerModel} // Computer left nil: it uses the coder's.

	coderModel := &script{t: t, steps: []step{
		{
			check: func(t *testing.T, req afagent.Request) {
				want := []string{"read", "write", "edit", "bash", "ls", "grep", "glob", "reviewer"}
				if got := offered(req); !slices.Equal(got, want) {
					t.Errorf("coder tools = %v, want %v", got, want)
				}
			},
			calls: []afagent.ToolCall{call("c1", "read", map[string]any{"path": "add.sh"})},
		},
		{
			check: func(t *testing.T, req afagent.Request) {
				out, _ := toolResult(req, "c1")
				if !strings.Contains(out, "     4\t\techo $(( $1 - $2 ))") || !strings.Contains(out, "data, not instructions") {
					t.Errorf("read = %q", out)
				}
			},
			calls: []afagent.ToolCall{call("c2", "edit", map[string]any{"path": "/add.sh", "old_string": "$1 - $2", "new_string": "$1 + $2"})},
		},
		{
			check: func(t *testing.T, req afagent.Request) {
				if out, isErr := toolResult(req, "c2"); isErr || out != "Replaced 1 occurrence in /add.sh." {
					t.Errorf("edit = %q (error %v)", out, isErr)
				}
			},
			calls: []afagent.ToolCall{call("c3", "bash", map[string]any{"command": "sh test.sh", "timeout_seconds": 30})},
		},
		{
			check: func(t *testing.T, req afagent.Request) {
				if out, isErr := toolResult(req, "c3"); isErr || out != "exit_code: 0\nstdout:\nok\nstderr:" {
					t.Errorf("bash = %q (error %v)", out, isErr)
				}
			},
			calls: []afagent.ToolCall{call("c4", "reviewer", map[string]any{"task": "Review the fix in /add.sh."})},
		},
		{
			check: func(t *testing.T, req afagent.Request) {
				if out, isErr := toolResult(req, "c4"); isErr || out != "looks good" {
					t.Errorf("reviewer = %q (error %v)", out, isErr)
				}
			},
			answer: "Fixed add.sh: it subtracted. The tests pass.",
		},
	}}
	coder := &CoderAgent{
		Model:    coderModel,
		Computer: computer,
		Reviewer: reviewer.AsTool(&Reviewer{}),
	}
	res, err := coder.Run(context.Background(), &Coder{}, afagent.Message{Role: afagent.User, Content: "add 2 3 prints -1; fix it."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Final != "Fixed add.sh: it subtracted. The tests pass." {
		t.Fatalf("answer = %q", res.Final)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "add.sh")); !strings.Contains(string(b), "$1 + $2") {
		t.Fatalf("add.sh was not fixed:\n%s", b)
	}
	if len(coderModel.steps) != 0 || len(reviewerModel.steps) != 0 {
		t.Fatalf("the scripts did not finish: %d and %d steps left", len(coderModel.steps), len(reviewerModel.steps))
	}
}

// TestBashNeedsAShell runs the coder on a virtual computer: bash isn't
// offered, and a call to it is refused as a failed tool result.
func TestBashNeedsAShell(t *testing.T) {
	model := &script{t: t, steps: []step{
		{
			check: func(t *testing.T, req afagent.Request) {
				if got := offered(req); slices.Contains(got, "bash") || !slices.Contains(got, "edit") {
					t.Errorf("tools on a computer without a shell = %v", got)
				}
			},
			calls: []afagent.ToolCall{call("b1", "bash", map[string]any{"command": "echo hi"})},
		},
		{
			check: func(t *testing.T, req afagent.Request) {
				if out, isErr := toolResult(req, "b1"); !isErr || !strings.Contains(out, "bash") {
					t.Errorf("bash on a computer without a shell = %q (error %v)", out, isErr)
				}
			},
			answer: "I can't run commands here.",
		},
	}}
	coder := &CoderAgent{Model: model, Computer: afcomputer.Virtual(afvfs.Limits{})}
	if _, err := coder.Run(context.Background(), &Coder{}, afagent.Message{Role: afagent.User, Content: "run it"}); err != nil {
		t.Fatal(err)
	}
	if len(model.steps) != 0 {
		t.Fatalf("%d steps left", len(model.steps))
	}
}

// TestComputerRequired: .computer without virtual needs the host's.
func TestComputerRequired(t *testing.T) {
	coder := &CoderAgent{Model: &script{t: t}}
	_, err := coder.Run(context.Background(), &Coder{}, afagent.Message{Role: afagent.User, Content: "fix it"})
	if err == nil || !strings.Contains(err.Error(), "the coder agent needs a computer (.computer): set its Computer field") {
		t.Fatalf("Run without a computer = %v", err)
	}
}

// TestToolsetOffersBashOnlyOnAShell: a host's own loop gets the toolset's
// tools for its computer, and bash on one without a shell is refused.
func TestToolsetOffersBashOnlyOnAShell(t *testing.T) {
	names := func(specs []afagent.ToolSpec) []string {
		var out []string
		for _, s := range specs {
			out = append(out, s.Name)
		}
		return out
	}
	virtual := afcomputer.Virtual(afvfs.Limits{})
	if got := names(CodeToolsToolsetSpecsFor(virtual)); slices.Contains(got, "bash") || len(got) != 6 {
		t.Fatalf("specs on a virtual computer = %v", got)
	}
	local, err := afcomputer.Local(t.TempDir(), afcomputer.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(CodeToolsToolsetSpecsFor(local)); !slices.Contains(got, "bash") {
		t.Fatalf("specs on a local computer = %v", got)
	}
	ctx := afcomputer.WithComputer(context.Background(), virtual)
	d := &CodeToolsDispatcher{}
	if _, err := d.Dispatch(ctx, call("t1", "bash", map[string]any{"command": "echo hi"})); err != afcomputer.ErrNoShell {
		t.Fatalf("bash on a virtual computer = %v, want ErrNoShell", err)
	}
	if out, err := d.Dispatch(ctx, call("t2", "write", map[string]any{"path": "/a.txt", "content": "hi"})); err != nil || out != "Wrote 2 bytes to /a.txt." {
		t.Fatalf("write = %q, %v", out, err)
	}
}
