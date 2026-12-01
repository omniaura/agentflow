package afagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afvfs"
)

// taskCall is a call of the orchestrator's "work" subagent tool.
func taskCall(id, task string) ToolCall {
	b, _ := json.Marshal(map[string]string{"task": task})
	return ToolCall{ID: id, Name: "work", Arguments: string(b)}
}

// turns is a model that answers each call with the next message, safe for
// the concurrent subagent runs that share it when keyed by task.
func turns(responses ...Message) Model {
	var mu sync.Mutex
	i := 0
	return ModelFunc(func(ctx context.Context, req Request) (Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(responses) {
			return Response{}, fmt.Errorf("unexpected model call %d", i+1)
		}
		i++
		return Response{Message: responses[i-1]}, nil
	})
}

// worker is a subagent for tests: per task, script returns the model's
// turns, and tools runs its tool calls.
type worker struct {
	script    func(task string) []Message
	tools     func(ctx context.Context, call ToolCall) (string, error)
	interrupt func(error) bool
	loopBreak int
	runs      atomic.Int32
	systems   sync.Map // task -> system prompt
	offered   sync.Map // task -> offered tool names
}

func (w *worker) subtask(task string) Subtask {
	return Subtask{
		Agent: "work",
		Task:  task,
		Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
			w.runs.Add(1)
			w.systems.Store(messages[0].Content, system)
			var names []string
			for _, t := range tools {
				names = append(names, t.Name)
			}
			w.offered.Store(messages[0].Content, names)
			l := Loop{
				Model:                   turns(w.script(messages[0].Content)...),
				System:                  system,
				Tools:                   append([]ToolSpec{{Name: "run_code"}}, tools...),
				Dispatch:                w.tools,
				InterruptTool:           w.interrupt,
				MaxConsecutiveToolCalls: w.loopBreak,
				StopOnLoopBreak:         w.loopBreak > 0,
			}
			res, err := l.Run(ctx, messages)
			return res, res.Final, err
		},
	}
}

func (w *worker) asTool(configure func(*Subtask)) func(ctx context.Context, task string) (string, error) {
	return func(ctx context.Context, task string) (string, error) {
		s := w.subtask(task)
		if configure != nil {
			configure(&s)
		}
		return RunSubtask(ctx, s)
	}
}

// orchestrator is a Loop whose "work" tool runs fn as a task.
func orchestrator(model Model, fn func(ctx context.Context, task string) (string, error), interrupt func(error) bool) *Loop {
	return &Loop{
		ResumableTasks:  interrupt != nil,
		Model:           model,
		Tools:           []ToolSpec{{Name: "work"}},
		InterruptTool:   interrupt,
		ConcurrentCall:  func(c ToolCall) bool { return c.Name == "work" },
		ConcurrentLimit: 4,
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
			var args struct {
				Task   string   `json:"task"`
				Inputs []string `json:"inputs"`
			}
			if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
				return "", err
			}
			return DispatchTask(ctx, call, "work", TaskRequest{Task: args.Task, Inputs: args.Inputs}, fn)
		},
	}
}

func envelope(t *testing.T, m Message) TaskEnvelope {
	t.Helper()
	var env TaskEnvelope
	if err := json.Unmarshal([]byte(m.Content), &env); err != nil {
		t.Fatalf("tool message %q is not an envelope: %v", m.Content, err)
	}
	return env
}

func read(t *testing.T, ws afvfs.FS, name string) string {
	t.Helper()
	b, err := ws.ReadFile(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLoopRunsConcurrentCallsTogetherUnderInterruptTool(t *testing.T) {
	parked := errors.New("approval required")
	model, _ := script(t, Message{ToolCalls: []ToolCall{
		{ID: "a", Name: "task"}, {ID: "b", Name: "task"}, {ID: "c", Name: "task"}, {ID: "d", Name: "other"},
	}})
	var started sync.WaitGroup
	started.Add(3)
	var ran sync.Map
	l := Loop{
		Model:           model,
		Tools:           []ToolSpec{{Name: "task"}, {Name: "other"}},
		InterruptTool:   func(err error) bool { return errors.Is(err, parked) },
		ConcurrentCall:  func(c ToolCall) bool { return c.Name == "task" },
		ConcurrentLimit: 3,
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
			ran.Store(call.ID, true)
			if call.Name == "task" {
				started.Done()
				// Every task of the group runs at once: each waits for the others.
				done := make(chan struct{})
				go func() { started.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					return "", errors.New("tasks did not run together")
				}
			}
			if call.ID == "b" {
				return "", parked
			}
			return "ok " + call.ID, nil
		},
	}
	res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if !errors.Is(err, parked) {
		t.Fatalf("err = %v", err)
	}
	if got := fmt.Sprint(res.Interrupted); got != fmt.Sprint([]ToolCall{{ID: "b", Name: "task"}}) {
		t.Errorf("Interrupted = %s", got)
	}
	// a and c finished; b is interrupted and d, after the group, never started.
	var ids []string
	for _, m := range res.Messages[2:] {
		ids = append(ids, m.ToolCallID+"="+m.Content)
	}
	if got := strings.Join(ids, " "); got != "a=ok a c=ok c" {
		t.Errorf("results = %s", got)
	}
	if _, ok := ran.Load("d"); ok {
		t.Error("a call after the interrupted group ran")
	}
	if res.ToolCalls != 3 {
		t.Errorf("ToolCalls = %d, want 3", res.ToolCalls)
	}
	if got := fmt.Sprint(Unanswered(res.Messages)); got != fmt.Sprint([]ToolCall{{ID: "b", Name: "task"}, {ID: "d", Name: "other"}}) {
		t.Errorf("Unanswered = %s", got)
	}
}

func TestLoopConcurrentLimitCapsCalls(t *testing.T) {
	for _, tt := range []struct {
		name               string
		concurrency, limit int
		want               int32
	}{
		{"group under the limit", 0, 2, 2},
		{"concurrency capped by the limit", 8, 3, 3},
		{"no limit runs in order", 0, 0, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model, _ := script(t, calls("t", "t", "t", "t", "t", "t"), Message{Content: "done"})
			var now, peak atomic.Int32
			l := Loop{
				Model: model, Tools: []ToolSpec{{Name: "t"}},
				Concurrency:     tt.concurrency,
				ConcurrentCall:  func(ToolCall) bool { return true },
				ConcurrentLimit: tt.limit,
				Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
					n := now.Add(1)
					for {
						p := peak.Load()
						if n <= p || peak.CompareAndSwap(p, n) {
							break
						}
					}
					time.Sleep(20 * time.Millisecond)
					now.Add(-1)
					return call.ID, nil
				},
			}
			res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
			if err != nil {
				t.Fatal(err)
			}
			if peak.Load() != tt.want {
				t.Errorf("peak = %d, want %d", peak.Load(), tt.want)
			}
			for i, m := range res.Messages[2:8] {
				if m.ToolCallID != fmt.Sprint("c", i) {
					t.Errorf("result %d is for %s", i, m.ToolCallID)
				}
			}
		})
	}
}

func TestLoopTaskInterrupt(t *testing.T) {
	for _, tt := range []struct {
		name      string
		resumable bool
	}{
		{"resumable tasks interrupt the run", true},
		{"otherwise the task is answered and the run stops after the batch", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model, _ := script(t, calls("a", "b"))
			l := Loop{
				Model: model, Tools: []ToolSpec{{Name: "a"}, {Name: "b"}}, Concurrency: 4, ResumableTasks: tt.resumable,
				Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
					if call.Name == "b" {
						return "", &TaskInterrupt{Agent: "b", Call: call, Reason: "approval", Pending: []ToolCall{{Name: "send"}}}
					}
					return "A", nil
				},
			}
			res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
			if tt.resumable {
				if tis := TaskInterrupts(err); len(tis) != 1 || tis[0].Call.ID != "c1" || len(res.Messages) != 3 {
					t.Fatalf("err = %v, messages = %+v", err, res.Messages)
				}
				return
			}
			if err != nil || res.StopReason != StopAwaitingApproval || len(Unanswered(res.Messages)) != 0 {
				t.Fatalf("err = %v, res = %+v", err, res)
			}
			if m := res.Messages[3]; !m.IsError || m.Content != `{"agent":"b","status":"needs_approval","pending":["send"],"error":"approval"}` {
				t.Fatalf("task result = %+v", m)
			}
		})
	}
}

func TestLoopStopOnLoopBreak(t *testing.T) {
	same := Message{ToolCalls: []ToolCall{{ID: "x", Name: "run_code", Arguments: `{"code":"1"}`}}}
	model, _ := script(t, same, same, same)
	l := Loop{
		Model: model, Tools: []ToolSpec{{Name: "run_code"}}, MaxConsecutiveToolCalls: 3, StopOnLoopBreak: true,
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) { return "1", nil },
	}
	res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if !errors.Is(err, ErrLoopBroken) || !res.LoopBroken || !strings.Contains(err.Error(), "run_code with the same arguments 3 turns in a row") {
		t.Fatalf("err = %v, res = %+v", err, res)
	}
	if len(Unanswered(res.Messages)) != 0 {
		t.Fatal("the repeated call was left unanswered")
	}
}

func TestCallInfoLeavesRefusedCallsOut(t *testing.T) {
	model, _ := script(t, calls("bad", "a", "b"), Message{Content: "done"})
	var mu sync.Mutex
	got := map[string]string{}
	l := Loop{
		Model: model, Tools: []ToolSpec{{Name: "a"}, {Name: "b"}, {Name: "bad"}},
		ValidateToolCall: func(ctx context.Context, c ToolCall) error {
			if c.Name == "bad" {
				return errors.New("bad")
			}
			return nil
		},
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
			info, ok := CallFromContext(ctx)
			mu.Lock()
			got[call.Name] = fmt.Sprint(ok, info.Turn, info.Index, len(info.Batch))
			mu.Unlock()
			return "", nil
		},
	}
	if _, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}}); err != nil {
		t.Fatal(err)
	}
	if got["a"] != "true 1 0 2" || got["b"] != "true 1 1 2" {
		t.Fatalf("call info = %v", got)
	}
}

func TestTasksGetNumberedFoldersAndEnvelopes(t *testing.T) {
	ctx := context.Background()
	w := &worker{
		script: func(task string) []Message {
			return []Message{
				{ToolCalls: []ToolCall{{ID: "r", Name: "run_code", Arguments: task}}},
				{Content: "answer to " + task},
			}
		},
		tools: func(ctx context.Context, call ToolCall) (string, error) {
			// Scramble the order the tasks finish in.
			if call.Arguments == "first" {
				time.Sleep(30 * time.Millisecond)
			}
			if err := afvfs.FromContext(ctx).WriteFile(ctx, "out.txt", []byte(call.Arguments)); err != nil {
				return "", err
			}
			if call.Arguments == "second" {
				return "", errors.New("boom")
			}
			return "ran", nil
		},
	}
	model, reqs := script(t,
		Message{ToolCalls: []ToolCall{taskCall("t1", "first"), taskCall("t2", "second"), taskCall("t3", "third")}},
		Message{Content: "all done"},
	)
	ws := afvfs.NewMemory(afvfs.Limits{})
	ctx, err := WithWorkspace(ctx, ws, nil, "work")
	if err != nil {
		t.Fatal(err)
	}
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Final != "all done" || len((*reqs)[1].Messages) != 5 {
		t.Fatalf("res = %+v", res)
	}
	for i, task := range []string{"first", "second", "third"} {
		n := i + 1
		if got := read(t, ws, fmt.Sprintf("/tasks/%d/task.md", n)); got != task {
			t.Errorf("task %d's task.md = %q, want %q", n, got, task)
		}
		if got := read(t, ws, fmt.Sprintf("/tasks/%d/result.md", n)); got != "answer to "+task {
			t.Errorf("task %d's result.md = %q", n, got)
		}
		env := envelope(t, res.Messages[2+i])
		want := TaskEnvelope{
			Task: n, Agent: "work", Status: TaskDone, Answer: "answer to " + task,
			Result: fmt.Sprintf("/tasks/%d/result.md", n), Files: []string{fmt.Sprintf("/tasks/%d/out.txt", n)},
			ToolsUsed: []TaskToolUse{{Name: "run_code", OK: true}},
		}
		if task == "second" {
			want.ToolsUsed = []TaskToolUse{{Name: "run_code", Error: "boom"}}
		}
		if env.JSON() != want.JSON() {
			t.Errorf("task %d's envelope =\n%s\nwant\n%s", n, env.JSON(), want.JSON())
		}
	}
}

func TestTaskFailureIsItsOwnEnvelope(t *testing.T) {
	w := &worker{script: func(task string) []Message { return nil }} // the model fails at once
	model, _ := script(t,
		Message{ToolCalls: []ToolCall{taskCall("t1", "doomed"), {ID: "x", Name: "work", Arguments: `{"task":"read","inputs":["/nope"]}`}}},
		Message{Content: "sorry"},
	)
	ctx, _ := WithWorkspace(context.Background(), afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil || res.Final != "sorry" {
		t.Fatalf("a failed task failed the batch: %v", err)
	}
	for i, wantErr := range []string{"unexpected model call 1", "input /nope"} {
		m := res.Messages[2+i]
		env := envelope(t, m)
		if !m.IsError || env.Status != TaskFailed || !strings.Contains(env.Error, wantErr) {
			t.Errorf("message %d = %+v", i, m)
		}
	}
}

func TestTaskThatRepeatsItselfFails(t *testing.T) {
	same := Message{ToolCalls: []ToolCall{{ID: "r", Name: "run_code", Arguments: "x"}}}
	w := &worker{
		script:    func(string) []Message { return []Message{same, same, same} },
		tools:     func(context.Context, ToolCall) (string, error) { return "x", nil },
		loopBreak: DefaultTaskLoopBreak,
	}
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "loop")}}, Message{Content: "gave up"})
	ctx, _ := WithWorkspace(context.Background(), afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	env := envelope(t, res.Messages[2])
	if env.Status != TaskFailed || !strings.Contains(env.Error, "repeated the same tool call") || len(env.ToolsUsed) != 3 {
		t.Fatalf("envelope = %s", env.JSON())
	}
}

func TestTaskSelectsToolsAndBuildsItsPrompt(t *testing.T) {
	available := []ToolSpec{{Name: "mail_search"}, {Name: "calendar_list"}, {Name: "drive_find"}, {Name: "secret"}}
	for _, tt := range []struct {
		name        string
		hide        bool
		pick        []string
		wantErr     string
		wantOffered string
		wantSystem  string
	}{
		{"selected tools are offered", false, []string{"drive_find", "mail_search"}, "", "[drive_find mail_search]", "Tools you can call:\ndrive_find()\nmail_search()"},
		{"hidden selected tools reach only the prompt", true, []string{"calendar_list"}, "", "[]", "Tools you can call:\ncalendar_list()"},
		{"a tool Allow hides can't be picked", false, []string{"secret"}, `SelectTools picked "secret", which is not an available tool`, "", ""},
		{"a tool picked twice", false, []string{"drive_find", "drive_find"}, "picked \"drive_find\" twice", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dispatched []string
			w := &worker{
				script: func(task string) []Message {
					return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}, {Content: "ok"}}
				},
				tools: func(ctx context.Context, call ToolCall) (string, error) {
					// A code tool calls the task's tools through TaskInfo.
					info := TaskFromContext(ctx)
					for _, name := range []string{"calendar_list", "mail_search"} {
						if _, err := info.Dispatch(ctx, ToolCall{Name: name}); err != nil {
							dispatched = append(dispatched, err.Error())
						}
					}
					return "ran", nil
				},
			}
			fn := w.asTool(func(s *Subtask) {
				s.Available = available
				s.Allow = func(ctx context.Context, tool string) bool { return tool != "secret" }
				s.HideSelected = tt.hide
				s.Select = func(ctx context.Context, task string, avail []ToolSpec) ([]ToolSpec, error) {
					if len(avail) != 3 {
						t.Errorf("Select saw %d tools, want the 3 allowed", len(avail))
					}
					var out []ToolSpec
					for _, p := range tt.pick {
						out = append(out, ToolSpec{Name: p})
					}
					return out, nil
				}
				s.Dispatch = func(ctx context.Context, call ToolCall) (string, error) { return "ok", nil }
				s.System = func(ctx context.Context, task string, tools []ToolSpec) (string, error) {
					lines := []string{"Tools you can call:"}
					for _, t := range tools {
						lines = append(lines, t.Name+"()")
					}
					return strings.Join(lines, "\n"), nil
				}
			})
			_, err := fn(context.Background(), "find it")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			offered, _ := w.offered.Load("find it")
			system, _ := w.systems.Load("find it")
			if fmt.Sprint(offered) != tt.wantOffered || system != tt.wantSystem {
				t.Errorf("offered %v with system %q", offered, system)
			}
			// The one of the two that wasn't selected is refused.
			if len(dispatched) != 1 || !strings.Contains(dispatched[0], "is not available in this task") {
				t.Errorf("dispatch errors = %v", dispatched)
			}
		})
	}
}

func TestTaskInputsAndSiblingFolders(t *testing.T) {
	ctx := context.Background()
	ws := afvfs.NewMemory(afvfs.Limits{})
	_ = ws.WriteFile(ctx, "/tasks/1/result.md", []byte("earlier result"))
	_ = ws.WriteFile(ctx, "/tasks/1/task.md", []byte("earlier task"))
	var reads []string
	w := &worker{
		script: func(task string) []Message {
			return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}, {Content: "ok"}}
		},
		tools: func(ctx context.Context, call ToolCall) (string, error) {
			fsys := afvfs.FromContext(ctx)
			for _, p := range []string{"/tasks/1/result.md", "/tasks/1/task.md"} {
				if b, err := fsys.ReadFile(ctx, p); err != nil {
					reads = append(reads, p+": "+fmt.Sprint(errors.Is(err, fs.ErrPermission)))
				} else {
					reads = append(reads, p+": "+string(b))
				}
			}
			return "", fsys.WriteFile(ctx, "/tasks/1/result.md", []byte("overwrite"))
		},
	}
	model, _ := script(t,
		Message{ToolCalls: []ToolCall{{ID: "t", Name: "work", Arguments: `{"task":"use it","inputs":["tasks/1/result.md"]}`}}},
		Message{Content: "done"},
	)
	ctx, _ = WithWorkspace(ctx, ws, nil, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	// Numbering continues after the folders already there.
	if got := read(t, ws, "/tasks/2/task.md"); got != "use it\n\nInputs:\n- /tasks/1/result.md\n" {
		t.Errorf("task.md = %q", got)
	}
	if got := strings.Join(reads, "; "); got != "/tasks/1/result.md: earlier result; /tasks/1/task.md: true" {
		t.Errorf("reads = %s", got)
	}
	if got := read(t, ws, "/tasks/1/result.md"); got != "earlier result" {
		t.Errorf("an input was overwritten: %q", got)
	}
	if env := envelope(t, res.Messages[2]); env.Task != 2 || env.ToolsUsed[0].OK || !strings.Contains(env.ToolsUsed[0].Error, "permission denied") {
		t.Errorf("envelope = %s", env.JSON())
	}
}

func TestTaskInterruptResumesWithoutRerunningSiblings(t *testing.T) {
	approval := errors.New("approval required: send_email")
	var approved atomic.Bool
	w := &worker{
		script: func(task string) []Message {
			return []Message{
				{ToolCalls: []ToolCall{{ID: "r1", Name: "run_code", Arguments: task}}},
				{Content: "finished " + task},
			}
		},
		tools: func(ctx context.Context, call ToolCall) (string, error) {
			if call.Arguments == "send" && !approved.Load() {
				return "", approval
			}
			_ = afvfs.FromContext(ctx).WriteFile(ctx, call.Arguments+".txt", []byte("x"))
			return "ran " + call.Arguments, nil
		},
		interrupt: func(err error) bool { return errors.Is(err, approval) },
	}
	model, reqs := script(t,
		Message{ToolCalls: []ToolCall{taskCall("t1", "read"), taskCall("t2", "send"), taskCall("t3", "sum")}},
		Message{Content: "all done"},
	)
	ws := afvfs.NewMemory(afvfs.Limits{})
	ctx, _ := WithWorkspace(context.Background(), ws, nil, "work")
	orch := orchestrator(model, w.asTool(nil), func(error) bool { return false })
	res, err := orch.Run(ctx, []Message{{Role: User, Content: "go"}})

	tis := TaskInterrupts(err)
	if len(tis) != 1 || !errors.Is(err, approval) {
		t.Fatalf("err = %v", err)
	}
	ti := tis[0]
	if ti.Task != 2 || ti.Folder != "/tasks/2" || ti.Call.ID != "t2" || ti.Text != "send" || len(ti.Pending) != 1 || ti.Pending[0].ID != "r1" || ti.Workspace != ws {
		t.Fatalf("interrupt = %+v", ti)
	}
	if _, err := json.Marshal(ti); err != nil {
		t.Fatalf("the interrupt doesn't marshal: %v", err)
	}
	// The siblings finished; only t2 is unanswered.
	if got := fmt.Sprint(Unanswered(res.Messages)); got != fmt.Sprint([]ToolCall{taskCall("t2", "send")}) {
		t.Fatalf("unanswered = %s", got)
	}
	if w.runs.Load() != 3 {
		t.Fatalf("runs = %d", w.runs.Load())
	}

	// Resuming before the pending call is answered is refused.
	if _, err := ResumeSubtask(context.Background(), w.subtask(""), ti, ti.Messages); err == nil {
		t.Fatal("resumed with an unanswered call")
	}
	// The user approves: the host runs the call and resumes the task.
	approved.Store(true)
	out, err := w.tools(afvfs.WithFS(context.Background(), &afvfs.View{FS: ws, Dir: ti.Folder}), ti.Pending[0])
	if err != nil {
		t.Fatal(err)
	}
	taskMsgs, err := Answer(ti.Messages, Message{ToolCallID: "r1", Content: out})
	if err != nil {
		t.Fatal(err)
	}
	// The resumed run's model answers at once: the call ran on approval.
	w.script = func(string) []Message { return []Message{{Content: "finished send"}} }
	msg, err := ResumeSubtask(context.Background(), w.subtask(""), ti, taskMsgs)
	if err != nil {
		t.Fatal(err)
	}
	env := envelope(t, msg)
	if msg.ToolCallID != "t2" || env.Status != TaskDone || env.Task != 2 || env.Answer != "finished send" || fmt.Sprint(env.Files) != "[/tasks/2/send.txt]" {
		t.Fatalf("resumed = %+v", msg)
	}
	if got := read(t, ws, "/tasks/2/result.md"); got != "finished send" {
		t.Errorf("result.md = %q", got)
	}

	orchMsgs, err := Answer(res.Messages, msg)
	if err != nil {
		t.Fatal(err)
	}
	// The batch's results are in call order again.
	for i, id := range []string{"t1", "t2", "t3"} {
		if orchMsgs[2+i].ToolCallID != id {
			t.Fatalf("result %d is for %s", i, orchMsgs[2+i].ToolCallID)
		}
	}
	ctx, _ = WithWorkspace(context.Background(), ti.Workspace, nil, "work")
	final, err := orch.Run(ctx, orchMsgs)
	if err != nil || final.Final != "all done" {
		t.Fatalf("resumed orchestrator: %v %+v", err, final)
	}
	if w.runs.Load() != 4 || len(*reqs) != 2 {
		t.Errorf("runs = %d, model calls = %d: a finished task ran again", w.runs.Load(), len(*reqs))
	}
}

func TestTaskInterruptAnswerWithoutResuming(t *testing.T) {
	ti := &TaskInterrupt{Task: 3, Agent: "work", Call: ToolCall{ID: "t3"}, Messages: []Message{
		{Role: User, Content: "x"}, {Role: Assistant, ToolCalls: []ToolCall{{ID: "r", Name: "send_email"}}},
	}}
	m := ti.Answer(TaskNeedsApproval, "the user declined")
	if m.ToolCallID != "t3" || !m.IsError || m.Content != `{"task":3,"agent":"work","status":"needs_approval","tools_used":[{"name":"send_email","ok":false,"error":"no result"}],"error":"the user declined"}` {
		t.Fatalf("message = %+v", m)
	}
}

func TestTasksCancelTogether(t *testing.T) {
	// The deadline ends the test if the tasks run one at a time, when the
	// first would wait for the second forever: it fails, as the error is
	// then DeadlineExceeded.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var started atomic.Int32
	w := &worker{
		script: func(task string) []Message {
			return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}, {Content: "x"}}
		},
		tools: func(ctx context.Context, call ToolCall) (string, error) {
			if started.Add(1) == 2 {
				cancel() // both tasks are in: cancel the run
			}
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "a"), taskCall("t2", "b")}})
	ctx, _ = WithWorkspace(ctx, afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	for i := range 2 {
		if env := envelope(t, res.Messages[2+i]); env.Status != TaskFailed && env.Status != TaskInterrupted {
			t.Errorf("task %d = %s", i+1, env.JSON())
		}
	}
}

func TestTasksWithoutAWorkspaceKeepPlainAnswers(t *testing.T) {
	w := &worker{script: func(task string) []Message { return []Message{{Content: "plain " + task}} }}
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "a")}}, Message{Content: "done"})
	res, err := orchestrator(model, w.asTool(nil), nil).Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if err != nil || res.Messages[2].Content != "plain a" {
		t.Fatalf("%v: %+v", err, res.Messages)
	}
}

func TestAnswer(t *testing.T) {
	batch := Message{Role: Assistant, ToolCalls: []ToolCall{{ID: "a"}, {ID: "b"}, {ID: "c"}}}
	msgs := []Message{{Role: User, Content: "go"}, batch, {Role: Tool, ToolCallID: "c", Content: "C"}}
	for _, tt := range []struct {
		name    string
		results []Message
		want    string
		err     bool
	}{
		{"puts results in call order", []Message{{ToolCallID: "b", Content: "B"}, {ToolCallID: "a", Content: "A"}}, "a=A b=B c=C", false},
		{"a call already answered", []Message{{ToolCallID: "c", Content: "again"}}, "", true},
		{"an unknown call", []Message{{ToolCallID: "z"}}, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := Answer(msgs, tt.results...)
			if tt.err {
				if err == nil {
					t.Fatal("no error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, m := range out[2:] {
				got = append(got, m.ToolCallID+"="+m.Content)
			}
			if strings.Join(got, " ") != tt.want || len(Unanswered(out)) != 0 {
				t.Fatalf("got %v", got)
			}
		})
	}
}

// An approval inside a task, with a caller that doesn't resume tasks, even
// one whose own InterruptTool matches the approval: the task is answered
// as needs_approval, its siblings finish, and the run stops after the
// batch with nothing unanswered.
func TestTaskApprovalPausesTheRun(t *testing.T) {
	approval := errors.New("approval required: mail_send")
	isApproval := func(err error) bool { return errors.Is(err, approval) }
	for _, tt := range []struct {
		name      string
		interrupt func(error) bool
	}{
		{"ungated caller", nil},
		{"caller whose InterruptTool matches the approval", isApproval},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := &worker{
				script: func(task string) []Message {
					return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code", Arguments: task}}}, {Content: "did " + task}}
				},
				tools: func(ctx context.Context, call ToolCall) (string, error) {
					if call.Arguments == "send" {
						return "", approval
					}
					return "ok", nil
				},
				interrupt: isApproval,
			}
			model, reqs := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "read"), taskCall("t2", "send"), taskCall("t3", "sum")}})
			l := orchestrator(model, w.asTool(nil), nil)
			l.InterruptTool = tt.interrupt
			ctx, _ := WithWorkspace(context.Background(), afvfs.NewMemory(afvfs.Limits{}), nil, "work")
			res, err := l.Run(ctx, []Message{{Role: User, Content: "go"}})
			if err != nil || res.StopReason != StopAwaitingApproval || len(*reqs) != 1 {
				t.Fatalf("err = %v, stop = %q, model calls = %d", err, res.StopReason, len(*reqs))
			}
			if p := Unanswered(res.Messages); len(p) != 0 {
				t.Fatalf("unanswered = %+v", p)
			}
			want := []string{
				`{"task":1,"agent":"work","status":"done","answer":"did read","result":"/tasks/1/result.md","tools_used":[{"name":"run_code","ok":true}]}`,
				`{"task":2,"agent":"work","status":"needs_approval","tools_used":[{"name":"run_code","ok":false,"error":"no result"}],"pending":["run_code"],"error":"approval required: mail_send"}`,
				`{"task":3,"agent":"work","status":"done","answer":"did sum","result":"/tasks/3/result.md","tools_used":[{"name":"run_code","ok":true}]}`,
			}
			for i, w := range want {
				if got := res.Messages[2+i].Content; got != w {
					t.Errorf("task %d =\n%s\nwant\n%s", i+1, got, w)
				}
			}
		})
	}
}

// A .workspace subagent run by a task that has no folder of its own nests
// its tasks in the nearest folder above it.
func TestNestedWorkspaceTaskInheritsTheFolder(t *testing.T) {
	ctx := context.Background()
	ws := afvfs.NewMemory(afvfs.Limits{})
	deep := func(ctx context.Context, task string) (string, error) {
		return RunSubtask(ctx, Subtask{Agent: "deep", Task: task, Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
			return Result{}, "deep done", afvfs.FromContext(ctx).WriteFile(ctx, "deep.txt", []byte("x"))
		}})
	}
	// mid has no workspace of its own: it calls inner without a board.
	inner := func(ctx context.Context, task string) (string, error) {
		return RunSubtask(ctx, Subtask{Agent: "inner", Task: task, Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
			// inner declares .workspace: it runs tasks in the view it got.
			ctx, err := WithWorkspace(ctx, afvfs.FromContext(ctx), messages, "deep")
			if err != nil {
				return Result{}, "", err
			}
			out, err := DispatchTask(ctx, taskCall("d1", "dig"), "deep", TaskRequest{Task: "dig"}, deep)
			return Result{}, out, err
		}})
	}
	mid := func(ctx context.Context, task string) (string, error) {
		return RunSubtask(ctx, Subtask{Agent: "mid", Task: task, Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
			out, err := DispatchTask(ctx, taskCall("i1", "go in"), "inner", TaskRequest{Task: "go in"}, inner)
			return Result{}, out, err
		}})
	}
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "start")}}, Message{Content: "done"})
	ctx, _ = WithWorkspace(ctx, ws, nil, "work")
	res, err := orchestrator(model, mid, nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	if env := envelope(t, res.Messages[2]); env.Status != TaskDone {
		t.Fatalf("envelope = %s", env.JSON())
	}
	for _, p := range []string{"/tasks/1/tasks/1/task.md", "/tasks/1/tasks/1/deep.txt"} {
		if _, err := ws.Stat(ctx, p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// A later run in a new workspace continues the numbering of the tasks its
// conversation already cites, so an old path never names a new task.
func TestTaskNumbersContinueFromTheConversation(t *testing.T) {
	history := []Message{
		{Role: User, Content: "earlier"},
		{Role: Assistant, ToolCalls: []ToolCall{taskCall("old", "x"), {ID: "other", Name: "lookup"}}},
		{Role: Tool, ToolCallID: "old", Content: `{"task":3,"agent":"work","status":"done"}`},
		{Role: Tool, ToolCallID: "other", Content: `{"task":9}`},
		{Role: Assistant, Content: "ok"},
		{Role: User, Content: "again"},
	}
	w := &worker{script: func(task string) []Message { return []Message{{Content: "ok"}} }}
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "new")}}, Message{Content: "done"})
	ws := afvfs.NewMemory(afvfs.Limits{})
	ctx, _ := WithWorkspace(context.Background(), ws, history, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, history)
	if err != nil {
		t.Fatal(err)
	}
	if env := envelope(t, res.Messages[len(history)+1]); env.Task != 4 {
		t.Fatalf("task = %d, want 4", env.Task)
	}
	if _, err := ws.Stat(ctx, "/tasks/3"); err == nil {
		t.Fatal("an old task's folder exists in the new workspace")
	}
}

// Tasks don't take the slots Concurrency gives the other calls.
func TestTasksDontCountAgainstConcurrency(t *testing.T) {
	model, _ := script(t, Message{ToolCalls: []ToolCall{
		{ID: "a", Name: "task"}, {ID: "b", Name: "task"}, {ID: "c", Name: "other"}, {ID: "d", Name: "other"},
	}}, Message{Content: "done"})
	var started sync.WaitGroup
	started.Add(4)
	l := Loop{
		Model: model, Tools: []ToolSpec{{Name: "task"}, {Name: "other"}},
		Concurrency: 2, ConcurrentLimit: 2,
		ConcurrentCall: func(c ToolCall) bool { return c.Name == "task" },
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
			started.Done()
			done := make(chan struct{})
			go func() { started.Wait(); close(done) }()
			select {
			case <-done:
				return "ok", nil
			case <-time.After(5 * time.Second):
				return "", errors.New("calls did not all run at once")
			}
		},
	}
	res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range res.Messages[2:6] {
		if m.IsError {
			t.Fatalf("%s: %s", m.ToolCallID, m.Content)
		}
	}
}

// After a JSON round trip, a nested task resumes behind its ancestors'
// views and as deep as it ran.
func TestResumeAfterARoundTripKeepsTheViewAndDepth(t *testing.T) {
	ctx := context.Background()
	ws := afvfs.NewMemory(afvfs.Limits{})
	for _, p := range []string{"/tasks/1/tasks/2/task.md", "/tasks/1/tasks/1/secret.md", "/tasks/2/secret.md", "/tasks/1/notes.md"} {
		_ = ws.WriteFile(ctx, p, []byte("x"))
	}
	orig := &TaskInterrupt{Task: 2, Folder: "/tasks/1/tasks/2", Agent: "work", Call: ToolCall{ID: "t2"}, Text: "t", Depth: 2,
		Messages: []Message{{Role: User, Content: "t"}, {Role: Assistant, ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}}}
	b, _ := json.Marshal(orig)
	var ti TaskInterrupt
	if err := json.Unmarshal(b, &ti); err != nil {
		t.Fatal(err)
	}
	var reads []string
	var depth int
	s := Subtask{Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
		depth = depthOf(ctx)
		for _, p := range []string{"/tasks/1/tasks/1/secret.md", "/tasks/2/secret.md", "/tasks/1/notes.md", "/tasks/1/tasks/2/task.md"} {
			_, err := afvfs.FromContext(ctx).ReadFile(ctx, p)
			reads = append(reads, fmt.Sprint(err == nil))
		}
		return Result{Messages: messages}, "ok", nil
	}}
	msgs, _ := Answer(ti.Messages, Message{ToolCallID: "r", Content: "ran"})
	if _, err := ResumeSubtask(afvfs.WithFS(ctx, ws), s, &ti, msgs); err != nil {
		t.Fatal(err)
	}
	// Siblings at both levels are hidden; the parent's own files and the
	// task's are not.
	if got := strings.Join(reads, " "); got != "false false true true" {
		t.Errorf("reads = %s", got)
	}
	if depth != 2 {
		t.Errorf("depth = %d, want 2", depth)
	}
}

func TestTaskInputsAreFilesOrEarlierTasks(t *testing.T) {
	for _, tt := range []struct {
		name, input, want string
	}{
		{"the root", "/", "not the whole workspace or every task"},
		{"every task", "/tasks", "not the whole workspace or every task"},
		{"its own folder", "/tasks/2", "the task's own folder"},
		{"a task running in this turn", "/tasks/1/result.md", "a task still running in this turn"},
		{"an earlier task", "/tasks/0/result.md", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ws := afvfs.NewMemory(afvfs.Limits{})
			// An earlier task: this turn's tasks are 1 and 2.
			_ = ws.WriteFile(ctx, "/tasks/0/result.md", []byte("earlier"))
			w := &worker{script: func(task string) []Message { return []Message{{Content: "ok"}} }}
			args, _ := json.Marshal(map[string]any{"task": "use", "inputs": []string{tt.input}})
			model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "first"), {ID: "t2", Name: "work", Arguments: string(args)}}}, Message{Content: "done"})
			ctx, _ = WithWorkspace(ctx, ws, nil, "work")
			res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
			if err != nil {
				t.Fatal(err)
			}
			env := envelope(t, res.Messages[3])
			if tt.want == "" {
				if env.Status != TaskDone {
					t.Fatalf("envelope = %s", env.JSON())
				}
				return
			}
			if env.Status != TaskFailed || !strings.Contains(env.Error, tt.want) {
				t.Fatalf("envelope = %s, want error %q", env.JSON(), tt.want)
			}
		})
	}
}

// A host with its own model loop runs a batch through RunBatch: tasks are
// numbered in call order per batch, even with the same turn number,
// capped by MaxTasks, and results come back in call order.
func TestRunBatchForAHostLoop(t *testing.T) {
	w := &worker{script: func(task string) []Message { return []Message{{Content: "did " + task}} }}
	fn := w.asTool(nil)
	ws := afvfs.NewMemory(afvfs.Limits{})
	ctx, _ := WithWorkspace(context.Background(), ws, nil, "work")
	var now, peak atomic.Int32
	dispatch := func(ctx context.Context, call ToolCall) (string, error) {
		if call.Name != "work" {
			return "looked", nil
		}
		n := now.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(10 * time.Millisecond)
		now.Add(-1)
		var args struct{ Task string }
		_ = json.Unmarshal([]byte(call.Arguments), &args)
		return DispatchTask(ctx, call, "work", TaskRequest{Task: args.Task}, fn)
	}
	isTask := func(c ToolCall) bool { return c.Name == "work" }
	first := RunBatch(ctx, Batch{Calls: []ToolCall{taskCall("a", "one"), {ID: "x", Name: "look"}, taskCall("b", "two"), taskCall("c", "three")},
		Dispatch: dispatch, TaskCall: isTask, MaxTasks: 2, Concurrency: 4})
	second := RunBatch(ctx, Batch{Calls: []ToolCall{taskCall("d", "four")}, Dispatch: dispatch, TaskCall: isTask, MaxTasks: 2})
	if first.Err != nil || second.Err != nil || first.Paused {
		t.Fatalf("errs = %v, %v", first.Err, second.Err)
	}
	var got []string
	for _, m := range append(first.Results, second.Results...) {
		if strings.HasPrefix(m.Content, "{") {
			env := envelope(t, m)
			got = append(got, fmt.Sprintf("%s=%d:%s", m.ToolCallID, env.Task, env.Answer))
		} else {
			got = append(got, m.ToolCallID+"="+m.Content)
		}
	}
	if s := strings.Join(got, " "); s != "a=1:did one x=looked b=2:did two c=3:did three d=4:did four" {
		t.Errorf("results = %s", s)
	}
	if peak.Load() > 2 {
		t.Errorf("%d tasks ran at once, MaxTasks is 2", peak.Load())
	}
}

// A code tool records the connected tools its program calls; they follow
// the call that ran them in the envelope's tools_used.
func TestRecordedToolUsesFillTheEnvelope(t *testing.T) {
	w := &worker{
		script: func(task string) []Message {
			return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}, {Content: "ok"}}
		},
		tools: func(ctx context.Context, call ToolCall) (string, error) {
			task := TaskFromContext(ctx)
			_, _ = task.Dispatch(ctx, ToolCall{Name: "mail_search"})
			_, _ = task.Dispatch(ctx, ToolCall{Name: "mail_send"})
			task.RecordToolUse(ctx, "web_fetch", errors.New("timed out"))
			return "ran", nil
		},
	}
	fn := w.asTool(func(s *Subtask) {
		s.Available = []ToolSpec{{Name: "mail_search"}}
		s.Dispatch = func(context.Context, ToolCall) (string, error) { return "[]", nil }
	})
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "search")}}, Message{Content: "done"})
	ctx, _ := WithWorkspace(context.Background(), afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := orchestrator(model, fn, nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"name":"run_code","ok":true},{"name":"mail_search","ok":true,"via":"run_code"},{"name":"mail_send","ok":false,"error":"tool mail_send is not available in this task","via":"run_code"},{"name":"web_fetch","ok":false,"error":"timed out","via":"run_code"}]`
	if b, _ := json.Marshal(envelope(t, res.Messages[2]).ToolsUsed); string(b) != want {
		t.Fatalf("tools_used =\n%s\nwant\n%s", b, want)
	}
}

// When the host pauses the run, such as when one task shows an approval
// card, running sibling tasks stop at their next turn as interrupted.
func TestPauseRunStopsSiblingTasks(t *testing.T) {
	approval := errors.New("approval required")
	paused, browsing := make(chan struct{}), make(chan struct{})
	var siblingTurns atomic.Int32
	w := &worker{
		script: func(task string) []Message {
			if task == "send" {
				return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code", Arguments: "send"}}}}
			}
			return []Message{
				{ToolCalls: []ToolCall{{ID: "r1", Name: "run_code", Arguments: "wait"}}},
				{ToolCalls: []ToolCall{{ID: "r2", Name: "run_code", Arguments: "more"}}},
				{Content: "never"},
			}
		},
		tools: func(ctx context.Context, call ToolCall) (string, error) {
			switch call.Arguments {
			case "send":
				select {
				case <-browsing: // the sibling is mid-turn when the card shows
				case <-ctx.Done():
					return "", ctx.Err()
				}
				PauseRun(ctx, "approval card shown")
				close(paused)
				return "", approval
			case "wait":
				siblingTurns.Add(1)
				close(browsing)
				select {
				case <-paused:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				return "refused: the turn is paused", nil
			}
			siblingTurns.Add(1)
			return "ran", nil
		},
		interrupt: func(err error) bool { return errors.Is(err, approval) },
	}
	model, reqs := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "send"), taskCall("t2", "browse")}})
	// If either task never reaches its tool, the other's wait ends here and
	// the test fails instead of stalling.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx, _ = WithWorkspace(ctx, afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil || res.StopReason != StopAwaitingApproval || len(*reqs) != 1 {
		t.Fatalf("err = %v, stop = %q", err, res.StopReason)
	}
	if env := envelope(t, res.Messages[2]); env.Status != TaskNeedsApproval {
		t.Errorf("send = %s", env.JSON())
	}
	if env := envelope(t, res.Messages[3]); env.Status != TaskInterrupted || !strings.Contains(env.Error, "paused") || siblingTurns.Load() != 1 {
		t.Errorf("browse = %s after %d tool calls", env.JSON(), siblingTurns.Load())
	}
	if len(Unanswered(res.Messages)) != 0 {
		t.Fatal("unanswered calls")
	}
}

func TestPauseRunStopsALoopBeforeItsNextTurn(t *testing.T) {
	model, reqs := script(t, calls("a"), Message{Content: "never"})
	l := Loop{Model: model, Tools: []ToolSpec{{Name: "a"}}, Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
		if !PauseRun(ctx, "card") {
			t.Error("the run has no pause scope")
		}
		return "ok", nil
	}}
	res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if err != nil || res.StopReason != StopPaused || len(*reqs) != 1 || len(Unanswered(res.Messages)) != 0 {
		t.Fatalf("err = %v, res = %+v", err, res)
	}
	if PauseRun(context.Background(), "x") {
		t.Fatal("paused a context without a scope")
	}
}

// A pre-model hook that pauses the run stops it before the model call.
func TestPauseRunFromBeforeTurnStopsBeforeTheModel(t *testing.T) {
	model, reqs := script(t)
	toolsForTurn := 0
	l := Loop{
		Model: model, Tools: []ToolSpec{{Name: "a"}},
		BeforeTurn: func(ctx context.Context, turn int, msgs []Message) ([]Message, error) {
			PauseRun(ctx, "card")
			return msgs, nil
		},
		ToolsForTurn: func(ctx context.Context, turn int, msgs []Message) ([]ToolSpec, error) {
			toolsForTurn++
			return []ToolSpec{{Name: "a"}}, nil
		},
	}
	res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if err != nil || res.StopReason != StopPaused || len(*reqs) != 0 {
		t.Fatalf("err = %v, stop = %q, model calls = %d", err, res.StopReason, len(*reqs))
	}
	// A run paused before it starts calls neither hook.
	ctx := WithPause(context.Background())
	PauseRun(ctx, "earlier")
	l.BeforeTurn = func(ctx context.Context, turn int, msgs []Message) ([]Message, error) {
		t.Error("BeforeTurn ran in a paused run")
		return msgs, nil
	}
	toolsForTurn = 0
	if res, err := l.Run(ctx, nil); err != nil || res.StopReason != StopPaused || toolsForTurn != 0 {
		t.Fatalf("err = %v, stop = %q, ToolsForTurn calls = %d", err, res.StopReason, toolsForTurn)
	}
}

// A failed task's result goes back to the model even when DeferTool
// matches every error: it is answered, not deferred.
func TestDeferToolLeavesTaskResultsAnswered(t *testing.T) {
	w := &worker{script: func(task string) []Message {
		if task == "bad" {
			return nil // the model call fails
		}
		return []Message{{Content: "did " + task}}
	}}
	model, reqs := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "bad"), taskCall("t2", "good")}}, Message{Content: "recovered"})
	l := orchestrator(model, w.asTool(nil), nil)
	l.DeferTool = func(err error) bool { return err != nil }
	ctx, _ := WithWorkspace(context.Background(), afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := l.Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil || res.Final != "recovered" || len(res.Deferred) != 0 || len(*reqs) != 2 {
		t.Fatalf("err = %v, res = %+v", err, res)
	}
	if env := envelope(t, res.Messages[2]); env.Status != TaskFailed || !res.Messages[2].IsError {
		t.Fatalf("t1 = %+v", res.Messages[2])
	}
	// An ordinary tool error still defers.
	model, _ = script(t, Message{ToolCalls: []ToolCall{{ID: "x", Name: "other"}}})
	l = &Loop{Model: model, Tools: []ToolSpec{{Name: "other"}}, DeferTool: func(err error) bool { return err != nil },
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) { return "", errors.New("parked") }}
	if res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}}); !errors.Is(err, ErrDeferred) || len(res.Deferred) != 1 {
		t.Fatalf("err = %v, deferred = %+v", err, res.Deferred)
	}
}

// With InterruptTool set and no ConcurrentLimit, tasks still run as a group
// up to Concurrency, as documented.
func TestGatedTasksFallBackToConcurrency(t *testing.T) {
	model, _ := script(t, Message{ToolCalls: []ToolCall{{ID: "a", Name: "task"}, {ID: "b", Name: "task"}}}, Message{Content: "done"})
	var started sync.WaitGroup
	started.Add(2)
	l := Loop{
		Model: model, Tools: []ToolSpec{{Name: "task"}},
		InterruptTool:  func(error) bool { return false },
		Concurrency:    2,
		ConcurrentCall: func(c ToolCall) bool { return c.Name == "task" },
		Dispatch: func(ctx context.Context, call ToolCall) (string, error) {
			started.Done()
			done := make(chan struct{})
			go func() { started.Wait(); close(done) }()
			select {
			case <-done:
				return "ok", nil
			case <-time.After(5 * time.Second):
				return "", errors.New("the tasks did not run at once")
			}
		},
	}
	res, err := l.Run(context.Background(), []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range res.Messages[2:4] {
		if m.IsError {
			t.Fatalf("%s: %s", m.ToolCallID, m.Content)
		}
	}
}

// A batch with a task waiting for approval and a deferred call ends with
// ErrDeferred and still says a task awaits approval.
func TestDeferredBatchKeepsTheApprovalStop(t *testing.T) {
	approval, parked := errors.New("approval required"), errors.New("parked")
	w := &worker{
		script: func(task string) []Message {
			return []Message{{ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}, {Content: "never"}}
		},
		tools:     func(ctx context.Context, call ToolCall) (string, error) { return "", approval },
		interrupt: func(err error) bool { return errors.Is(err, approval) },
	}
	fn := w.asTool(nil)
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "send"), {ID: "p", Name: "park"}}})
	l := orchestrator(model, fn, nil)
	l.DeferTool = func(err error) bool { return errors.Is(err, parked) }
	inner := l.Dispatch
	l.Dispatch = func(ctx context.Context, call ToolCall) (string, error) {
		if call.Name == "park" {
			return "", parked
		}
		return inner(ctx, call)
	}
	ctx, _ := WithWorkspace(context.Background(), afvfs.NewMemory(afvfs.Limits{}), nil, "work")
	res, err := l.Run(ctx, []Message{{Role: User, Content: "go"}})
	if !errors.Is(err, ErrDeferred) || res.StopReason != StopAwaitingApproval || len(res.Deferred) != 1 {
		t.Fatalf("err = %v, stop = %q, deferred = %+v", err, res.StopReason, res.Deferred)
	}
	if env := envelope(t, res.Messages[2]); env.Status != TaskNeedsApproval {
		t.Fatalf("t1 = %s", env.JSON())
	}
}

// A task that ran in a folder can't resume without its workspace: after a
// JSON round trip the host must pass it in the context.
func TestResumeNeedsTheWorkspaceOfATaskFolder(t *testing.T) {
	ti := &TaskInterrupt{Task: 1, Folder: "/tasks/1", Agent: "work", Call: ToolCall{ID: "t1"}, Text: "t", Depth: 1,
		Messages: []Message{{Role: User, Content: "t"}, {Role: Assistant, ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}},
		Pending:  []ToolCall{{ID: "r", Name: "run_code"}}}
	ran := false
	s := Subtask{Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
		ran = true
		return Result{Messages: messages}, "ok", nil
	}}
	msgs, _ := Answer(ti.Messages, Message{ToolCallID: "r", Content: "ran"})
	if _, err := ResumeSubtask(context.Background(), s, ti, msgs); err == nil || !strings.Contains(err.Error(), "afvfs.WithFS") || ran {
		t.Fatalf("err = %v, ran = %v", err, ran)
	}
	if _, err := ti.Context(context.Background(), nil); err == nil {
		t.Fatal("Context restored no workspace without an error")
	}
	// A task without a folder resumes as before.
	ti.Folder, ti.Task = "", 0
	if m, err := ResumeSubtask(context.Background(), s, ti, msgs); err != nil || m.Content != "ok" {
		t.Fatalf("m = %+v, err = %v", m, err)
	}
}

// Each RunBatch call is its own batch: two with the same turn and call IDs
// get different task folders.
func TestRunBatchesNeverShareTaskFolders(t *testing.T) {
	w := &worker{script: func(task string) []Message { return []Message{{Content: "did " + task}} }}
	fn := w.asTool(nil)
	ws := afvfs.NewMemory(afvfs.Limits{})
	ctx, _ := WithWorkspace(context.Background(), ws, nil, "work")
	dispatch := func(ctx context.Context, call ToolCall) (string, error) {
		var args struct{ Task string }
		_ = json.Unmarshal([]byte(call.Arguments), &args)
		return DispatchTask(ctx, call, "work", TaskRequest{Task: args.Task}, fn)
	}
	isTask := func(c ToolCall) bool { return c.Name == "work" }
	var got []int
	for _, task := range []string{"one", "two"} {
		r := RunBatch(ctx, Batch{Calls: []ToolCall{taskCall("a", task)}, Dispatch: dispatch, TaskCall: isTask})
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		got = append(got, envelope(t, r.Results[0]).Task)
	}
	if fmt.Sprint(got) != "[1 2]" {
		t.Fatalf("tasks = %v", got)
	}
	if read(t, ws, "/tasks/1/result.md") != "did one" || read(t, ws, "/tasks/2/result.md") != "did two" {
		t.Fatal("a batch overwrote another's task folder")
	}
}

// A nested task resumes with the inputs the tasks above it were granted,
// as in its live run; their other siblings stay hidden.
func TestResumeRestoresAncestorInputGrants(t *testing.T) {
	ctx := context.Background()
	ws := afvfs.NewMemory(afvfs.Limits{})
	for _, p := range []string{"/tasks/1/result.md", "/tasks/3/secret.md"} {
		_ = ws.WriteFile(ctx, p, []byte("x"))
	}
	reads := func(ctx context.Context) string {
		var out []string
		for _, p := range []string{"/tasks/1/result.md", "/tasks/3/secret.md"} {
			_, err := afvfs.FromContext(ctx).ReadFile(ctx, p)
			out = append(out, fmt.Sprint(err == nil))
		}
		return strings.Join(out, " ")
	}
	var live string
	inner := func(ctx context.Context, task string) (string, error) {
		return RunSubtask(ctx, Subtask{Agent: "inner", Task: task, Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
			live = reads(ctx)
			call := ToolCall{ID: "r", Name: "send"}
			return Result{Messages: append(messages, Message{Role: Assistant, ToolCalls: []ToolCall{call}}), Interrupted: []ToolCall{call}}, "", errors.New("approval required")
		}})
	}
	var caught *TaskInterrupt
	outer := func(ctx context.Context, task string) (string, error) {
		return RunSubtask(ctx, Subtask{Agent: "outer", Task: task, Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
			ctx, err := WithWorkspace(ctx, afvfs.FromContext(ctx), messages, "inner")
			if err != nil {
				return Result{}, "", err
			}
			call := ToolCall{ID: "i1", Name: "inner"}
			_, err = DispatchTask(WithCall(ctx, CallInfo{Batch: []ToolCall{call}, ResumableTasks: true}), call, "inner",
				TaskRequest{Task: "use it", Inputs: []string{"/tasks/1/result.md"}}, inner)
			if !errors.As(err, &caught) {
				return Result{}, "", fmt.Errorf("inner: %v", err)
			}
			return Result{}, "outer done", nil
		}})
	}
	wsCtx, _ := WithWorkspace(ctx, ws, nil, "outer")
	call := ToolCall{ID: "o1", Name: "outer"}
	if _, err := DispatchTask(WithCall(wsCtx, CallInfo{Batch: []ToolCall{call}}), call, "outer",
		TaskRequest{Task: "go", Inputs: []string{"/tasks/1/result.md"}}, outer); err != nil {
		t.Fatal(err)
	}
	if caught == nil || caught.Folder != "/tasks/4/tasks/1" || live != "true false" {
		t.Fatalf("interrupt folder = %q, live reads = %s", caught.Folder, live)
	}
	b, _ := json.Marshal(caught)
	var ti TaskInterrupt
	if err := json.Unmarshal(b, &ti); err != nil {
		t.Fatal(err)
	}
	var resumed string
	s := Subtask{Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
		resumed = reads(ctx)
		return Result{Messages: messages}, "ok", nil
	}}
	msgs, _ := Answer(ti.Messages, Message{ToolCallID: "r", Content: "sent"})
	if _, err := ResumeSubtask(afvfs.WithFS(ctx, ws), s, &ti, msgs); err != nil {
		t.Fatal(err)
	}
	if resumed != live {
		t.Fatalf("resumed reads = %s, live = %s", resumed, live)
	}
	if _, err := ti.Context(afvfs.WithFS(ctx, ws), nil); err != nil {
		t.Fatalf("Context: %v", err)
	}
}

// failingResults is a workspace that refuses to write result.md.
type failingResults struct{ afvfs.FS }

func (f failingResults) WriteFile(ctx context.Context, name string, data []byte) error {
	if strings.HasSuffix(name, "/"+ResultFile) {
		return errors.New("disk full")
	}
	return f.FS.WriteFile(ctx, name, data)
}

// A task whose long answer can't be saved fails: the caller would get only
// its excerpt. A short answer needs no result.md.
func TestTruncatedAnswerNeedsItsResultFile(t *testing.T) {
	long := strings.Repeat("a", TaskAnswerBytes+10)
	w := &worker{script: func(task string) []Message {
		if task == "long" {
			return []Message{{Content: long}}
		}
		return []Message{{Content: "short"}}
	}}
	model, _ := script(t, Message{ToolCalls: []ToolCall{taskCall("t1", "long"), taskCall("t2", "short")}}, Message{Content: "done"})
	ctx, _ := WithWorkspace(context.Background(), failingResults{afvfs.NewMemory(afvfs.Limits{})}, nil, "work")
	res, err := orchestrator(model, w.asTool(nil), nil).Run(ctx, []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	if env := envelope(t, res.Messages[2]); env.Status != TaskFailed || !env.AnswerTruncated || !strings.Contains(env.Error, "disk full") || !res.Messages[2].IsError {
		t.Fatalf("long = %+v", res.Messages[2])
	}
	if env := envelope(t, res.Messages[3]); env.Status != TaskDone || env.Answer != "short" {
		t.Fatalf("short = %s", env.JSON())
	}
}

// ResumeSubtask checks the continuation against the calls the task left
// pending, not only the conversation it is given.
func TestResumeChecksTheSavedPendingCalls(t *testing.T) {
	ti := &TaskInterrupt{Agent: "work", Call: ToolCall{ID: "t1"}, Text: "t",
		Messages: []Message{{Role: User, Content: "t"}, {Role: Assistant, ToolCalls: []ToolCall{{ID: "r", Name: "run_code"}}}},
		Pending:  []ToolCall{{ID: "r", Name: "run_code"}}}
	s := Subtask{Run: func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error) {
		t.Error("the task ran with a call unanswered")
		return Result{}, "", nil
	}}
	for _, msgs := range [][]Message{nil, {{Role: User, Content: "t"}}} {
		if _, err := ResumeSubtask(context.Background(), s, ti, msgs); err == nil || !strings.Contains(err.Error(), "r (run_code) has no result") {
			t.Fatalf("err = %v", err)
		}
	}
}
