package afagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/omniaura/agentflow/runtime/afcomputer"
	"github.com/omniaura/agentflow/runtime/afvfs"
)

// Subagent tasks: an agent named in another agent's .tools runs as a task.
// In a run with a workspace (WithWorkspace), each task gets a folder,
// /tasks/<n>/, holding task.md and result.md, and its run reads and writes
// the workspace through a view scoped to that folder. The calling model gets
// a TaskEnvelope the harness builds from the run's trace, not the subagent's
// own account of it.

// Task folder layout.
const (
	// TasksDir holds the task folders of a run's workspace.
	TasksDir = "/tasks"
	// TaskFile holds a task's text, and ResultFile its whole answer.
	TaskFile   = "task.md"
	ResultFile = "result.md"
)

// Bounds of a TaskEnvelope.
const (
	// TaskAnswerBytes bounds the answer excerpt; the whole answer is in
	// result.md.
	TaskAnswerBytes = 1500
	// TaskToolsUsed bounds the tool-call summary.
	TaskToolsUsed = 24
	// taskErrorBytes bounds error texts.
	taskErrorBytes = 300
)

// DefaultTaskLoopBreak is how many identical consecutive tool calls end a
// task run as failed when its agent sets no MaxConsecutiveToolCalls.
const DefaultTaskLoopBreak = 3

// Task statuses.
const (
	// TaskDone is a task that finished with an answer.
	TaskDone = "done"
	// TaskPartial is a task that answered under its turn or tool-call
	// limit, so it may have stopped short.
	TaskPartial = "partial"
	// TaskFailed is a task that ended in an error, or repeated itself.
	TaskFailed = "failed"
	// TaskInterrupted is a task a hook stopped or a canceled context ended.
	TaskInterrupted = "interrupted"
	// TaskNeedsApproval is a task waiting on its host, such as for a
	// user's approval; see TaskInterrupt.Answer.
	TaskNeedsApproval = "needs_approval"
)

// TaskRequest is what a model asks of a subagent: the task, and optionally
// workspace files it may read and a short label.
type TaskRequest struct {
	Task string
	// Inputs are workspace paths, such as an earlier task's folder or
	// result.md, the task may read. Other tasks' folders are hidden from it.
	Inputs []string
	Label  string
}

// TaskEnvelope is what the calling model gets for a task in a run with a
// workspace: compact JSON, built by the harness from the task's run.
type TaskEnvelope struct {
	// Task is the task's number: its folder is /tasks/<Task>/.
	Task   int    `json:"task,omitempty"`
	Label  string `json:"label,omitempty"`
	Agent  string `json:"agent"`
	Status string `json:"status"`
	// Answer is at most TaskAnswerBytes of the answer; AnswerTruncated
	// says there is more in Result.
	Answer          string `json:"answer,omitempty"`
	AnswerTruncated bool   `json:"answer_truncated,omitempty"`
	// Result is the path of result.md, which holds the whole answer.
	Result string `json:"result,omitempty"`
	// Files are the files in the task's folder besides task.md and
	// result.md: what its run wrote, since a task writes only there.
	Files []string `json:"files,omitempty"`
	// ToolsUsed are the task's tool calls, in order, from its
	// conversation; MoreToolsUsed counts those past TaskToolsUsed.
	ToolsUsed     []TaskToolUse `json:"tools_used,omitempty"`
	MoreToolsUsed int           `json:"more_tools_used,omitempty"`
	// Pending names the tools of the calls a TaskNeedsApproval task was
	// waiting on, such as the write the user must approve.
	Pending []string `json:"pending,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// TaskToolUse is one tool call of a task.
type TaskToolUse struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Via is the task's own tool whose run made this call, such as
	// run_code for a connected tool its program called (RecordToolUse).
	Via string `json:"via,omitempty"`
}

// JSON returns the envelope as compact JSON.
func (e TaskEnvelope) JSON() string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(e)
	return strings.TrimSuffix(b.String(), "\n")
}

// failed reports whether the calling model gets the envelope as a failed
// tool result.
func (e TaskEnvelope) failed() bool {
	return e.Status != TaskDone && e.Status != TaskPartial
}

// TaskError is a task whose call is answered with a failed result: it
// failed, was interrupted, or waits for its host (TaskNeedsApproval). Its
// message is the envelope's JSON, so the calling model reads it as the
// tool result. It wraps the run's error, if any, but never an
// interruption: a TaskError never interrupts the caller's run.
type TaskError struct {
	Envelope TaskEnvelope
	Err      error
	// Interrupt is the task's interruption, for a TaskNeedsApproval task:
	// what it was waiting on, for the host to show or record.
	Interrupt *TaskInterrupt
}

func (e *TaskError) Error() string { return e.Envelope.JSON() }

func (e *TaskError) Unwrap() error { return e.Err }

// TaskInterrupt is a subagent task whose run was interrupted or deferred
// (its InterruptTool or DeferTool matched an error, or a hook stopped it
// with calls unanswered), such as for a user's approval. It ends the
// calling agent's run, which returns it, so the host can resolve it and
// resume the task with the subagent's ResumeTask, then the caller.
// Its exported fields marshal to JSON, so a host can keep it while it
// waits; Err, Workspace and Computer don't.
type TaskInterrupt struct {
	// Task and Folder are the task's number and folder; 0 and "" in a run
	// without a workspace.
	Task   int    `json:"task,omitempty"`
	Folder string `json:"folder,omitempty"`
	Agent  string `json:"agent"`
	Label  string `json:"label,omitempty"`
	// Call is the calling agent's tool call that ran the task: the host
	// answers it once the task is resolved.
	Call ToolCall `json:"call"`
	// Text and Inputs are the task as the model wrote it.
	Text   string   `json:"text"`
	Inputs []string `json:"inputs,omitempty"`
	// System and Tools are the task run's system prompt and selected
	// tools, which ResumeTask reuses as they are, byte for byte.
	System string     `json:"system"`
	Tools  []ToolSpec `json:"tools,omitempty"`
	// Messages is the task's conversation, ending with the batch that
	// holds Pending, the calls without a result.
	Messages []Message  `json:"messages"`
	Pending  []ToolCall `json:"pending"`
	Usage    Usage      `json:"usage"`
	// Files are the workspace paths the task wrote before it stopped.
	Files []string `json:"files,omitempty"`
	// Used are the calls the task's code made (RecordToolUse), by the
	// task's call that made them.
	Used map[string][]TaskToolUse `json:"used,omitempty"`
	// Reason is Err's message.
	Reason string `json:"reason"`
	// Err is what interrupted the task: the error InterruptTool matched,
	// ErrDeferred, a hook's *StopError, or a nested task's *TaskInterrupt.
	Err error `json:"-"`
	// Depth is how deep in subagents the task ran (see Nest); a resumed
	// task runs at the same depth.
	Depth int `json:"depth"`
	// Grants are the inputs of the tasks above this one, by their folders:
	// what their views let them, and so this task, read in other tasks'
	// folders. Resuming rebuilds those views with them.
	Grants map[string][]string `json:"grants,omitempty"`
	// Workspace is the run's workspace, for resuming in it. A run whose
	// workspace was made for it (an in-memory .workspace) loses it
	// otherwise.
	Workspace afvfs.FS `json:"-"`
	// Computer is the computer the task ran on: its caller's, or its own
	// (such as a .computer virtual agent's), for resuming it there.
	Computer afcomputer.Computer `json:"-"`
}

// taskComputer is the computer a task ran on: the one its run set, or
// else its caller's.
func taskComputer(ran afcomputer.Computer, ctx context.Context) afcomputer.Computer {
	if ran != nil {
		return ran
	}
	return afcomputer.FromContext(ctx)
}

func (e *TaskInterrupt) Error() string {
	if e.Task > 0 {
		return fmt.Sprintf("afagent: task %d (%s) was interrupted: %s", e.Task, e.Agent, e.Reason)
	}
	return fmt.Sprintf("afagent: task %s was interrupted: %s", e.Agent, e.Reason)
}

func (e *TaskInterrupt) Unwrap() error { return e.Err }

// Answer returns a tool message that answers the calling agent's Call
// without resuming the task, such as when the user declines: an envelope
// with status, such as TaskNeedsApproval or TaskFailed, and note as its
// error.
func (e *TaskInterrupt) Answer(status, note string) Message {
	env := e.envelope(status, note)
	return Message{Role: Tool, ToolCallID: e.Call.ID, Content: env.JSON(), IsError: env.failed()}
}

func (e *TaskInterrupt) envelope(status, note string) TaskEnvelope {
	env := TaskEnvelope{Task: e.Task, Label: e.Label, Agent: e.Agent, Status: status, Files: e.Files, Error: bound(note, taskErrorBytes)}
	env.ToolsUsed, env.MoreToolsUsed = toolsUsed(e.Messages, e.Used)
	for _, c := range e.Pending {
		env.Pending = append(env.Pending, c.Name)
	}
	return env
}

// Context returns ctx as the task's tools saw it, for a host running an
// approved pending call itself: TaskFromContext gives the task, whose
// Dispatch runs its selected tools with dispatch (the agent's
// DispatchAdditional), and afvfs.FromContext its view of the workspace.
func (e *TaskInterrupt) Context(ctx context.Context, dispatch func(context.Context, ToolCall) (string, error)) (context.Context, error) {
	slot := &taskSlot{agent: e.Agent, call: e.Call, number: e.Task, req: TaskRequest{Task: e.Text, Inputs: e.Inputs, Label: e.Label}, grants: e.Grants}
	ws, err := e.workspace(ctx)
	if err != nil {
		return ctx, err
	}
	if ws != nil {
		if err := slot.attach(ctx, ancestors(ws, e.Folder, e.Grants), ws, e.Folder, e.Inputs, nil); err != nil {
			return ctx, err
		}
	}
	ctx = slot.context(ctx, Subtask{Agent: e.Agent, Dispatch: dispatch}, e.Tools)
	// What the host runs here is the task's: record it in e.Used, under
	// the pending call when there is one.
	if e.Used == nil {
		e.Used = map[string][]TaskToolUse{}
	}
	TaskFromContext(ctx).used = &toolUses{byID: e.Used}
	if len(e.Pending) == 1 {
		ctx = WithCall(ctx, CallInfo{Batch: e.Pending})
	}
	return ctx, nil
}

// workspace returns the workspace the task's folder is in: e.Workspace, or
// after a JSON round trip the one in ctx (afvfs.WithFS). A task with a
// folder needs one, or its view and result.md would be lost; a task without
// a folder gets nil.
func (e *TaskInterrupt) workspace(ctx context.Context) (afvfs.FS, error) {
	if e.Folder == "" {
		return nil, nil
	}
	if e.Workspace != nil {
		return e.Workspace, nil
	}
	if ws := afvfs.FromContext(ctx); ws != nil {
		return ws, nil
	}
	return nil, fmt.Errorf("afagent: task %d ran in the workspace folder %s: pass the workspace in the context (afvfs.WithFS) to resume it", e.Task, e.Folder)
}

// TaskInterrupts returns the task interruptions err holds: one, or each of
// a batch whose parallel tasks were interrupted together (errors.Join).
func TaskInterrupts(err error) []*TaskInterrupt {
	var out []*TaskInterrupt
	var walk func(error)
	walk = func(err error) {
		if ti, ok := err.(*TaskInterrupt); ok {
			out = append(out, ti)
			return
		}
		switch u := err.(type) {
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				walk(e)
			}
		case interface{ Unwrap() error }:
			if e := u.Unwrap(); e != nil {
				walk(e)
			}
		}
	}
	if err != nil {
		walk(err)
	}
	return out
}

// TaskInfo describes the task a run is for, to the host's tools: a code
// tool calls the task's selected tools through Dispatch, and reads and
// writes files through afvfs.FromContext.
type TaskInfo struct {
	Agent  string
	Task   string
	Label  string
	Number int
	// Folder is the task's writable folder; "" without a workspace.
	Folder string
	Inputs []string
	// Tools are the tools selected for the task, in the order SelectTools
	// gave them.
	Tools    []ToolSpec
	dispatch func(context.Context, ToolCall) (string, error)
	used     *toolUses
	// grants are the inputs of this task and the tasks above it, by folder:
	// what the tasks it starts inherit (TaskInterrupt.Grants).
	grants map[string][]string
}

// RecordToolUse records that the task's code called the tool name, which
// failed with err when it isn't nil: the task's envelope lists it in
// tools_used, after the call of the task's own tool that ran it (from
// ctx). Dispatch records its calls itself; a host whose code tool runs
// tools another way records them with this.
func (t *TaskInfo) RecordToolUse(ctx context.Context, name string, err error) {
	if t == nil || t.used == nil {
		return
	}
	use := TaskToolUse{Name: name, OK: err == nil}
	if err != nil {
		use.Error = bound(err.Error(), taskErrorBytes)
	}
	id := ""
	if info, ok := CallFromContext(ctx); ok && info.Index < len(info.Batch) {
		id = info.Batch[info.Index].ID
	}
	t.used.record(id, use)
}

// Allows reports whether the task may call the tool named name.
func (t *TaskInfo) Allows(name string) bool {
	for _, s := range t.Tools {
		if s.Name == name {
			return true
		}
	}
	return false
}

// Dispatch runs call through the agent's DispatchAdditional if the tool
// was selected for the task, and refuses it otherwise.
func (t *TaskInfo) Dispatch(ctx context.Context, call ToolCall) (out string, err error) {
	defer func() { t.RecordToolUse(ctx, call.Name, err) }()
	if !t.Allows(call.Name) {
		return "", fmt.Errorf("tool %s is not available in this task", call.Name)
	}
	if t.dispatch == nil {
		return "", errors.New("additional tools need a dispatcher")
	}
	return t.dispatch(ctx, call)
}

type taskInfoKey struct{}

// TaskFromContext returns the task a run with ctx is for, or nil.
func TaskFromContext(ctx context.Context) *TaskInfo {
	t, _ := ctx.Value(taskInfoKey{}).(*TaskInfo)
	return t
}

func depthOf(ctx context.Context) int {
	d, _ := ctx.Value(depthKey{}).(int)
	return d
}

// taskBoard numbers the tasks of one run with a workspace.
type taskBoard struct {
	ws    afvfs.FS
	depth int
	// root is the folder the board's /tasks lives in: "" at the top, or
	// the folder of the task whose run this is.
	root  string
	names map[string]bool

	mu   sync.Mutex
	next int
	// planKey identifies the batch planned: its *batchPlan, or for a host's
	// WithCall its turn and call IDs.
	planKey any
	planned map[int]int
}

type boardKey struct{}

// WithWorkspace returns ctx with ws as the workspace of the agent run about
// to start with it on messages: its tools see it through afvfs.FromContext,
// and its calls to the tools named in taskTools, its subagents, run as
// tasks with folders in it. Task numbers continue after the folders already
// in ws and the tasks the conversation's envelopes name, so a later run,
// even in a new workspace, never gives a new task an earlier task's path. A
// nil ws returns ctx as it is.
func WithWorkspace(ctx context.Context, ws afvfs.FS, messages []Message, taskTools ...string) (context.Context, error) {
	if ws == nil {
		return ctx, nil
	}
	b := &taskBoard{ws: ws, depth: depthOf(ctx), names: map[string]bool{}, next: 1}
	// In a task's view, tasks nest in the task's own folder.
	if v, ok := ws.(*afvfs.View); ok && v.Dir != "" {
		b.root = v.Dir
	} else if t := TaskFromContext(ctx); t != nil && t.Folder != "" {
		b.root = t.Folder
	}
	for _, n := range taskTools {
		b.names[n] = true
	}
	b.next = max(b.next, lastTask(messages, b.names)+1)
	entries, err := ws.ReadDir(ctx, path.Join("/", b.root, TasksDir))
	switch {
	case err == nil:
		for _, e := range entries {
			if n, err := strconv.Atoi(path.Base(e.Path)); err == nil && e.Dir && n >= b.next {
				b.next = n + 1
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return ctx, err
	}
	ctx = afvfs.WithFS(ctx, ws)
	return context.WithValue(ctx, boardKey{}, b), nil
}

// lastTask returns the highest task number the envelopes in messages name,
// for calls of the tools in names.
func lastTask(messages []Message, names map[string]bool) int {
	tasks := map[string]bool{}
	n := 0
	for _, m := range messages {
		for _, c := range m.ToolCalls {
			if names[c.Name] {
				tasks[c.ID] = true
			}
		}
		if m.Role != Tool || !tasks[m.ToolCallID] {
			continue
		}
		var env struct {
			Task int `json:"task"`
		}
		if json.Unmarshal([]byte(m.Content), &env) == nil {
			n = max(n, env.Task)
		}
	}
	return n
}

// boardAt returns the board of the run dispatching with ctx, if it has one.
func boardAt(ctx context.Context) *taskBoard {
	b, _ := ctx.Value(boardKey{}).(*taskBoard)
	if b == nil || b.depth != depthOf(ctx) {
		return nil
	}
	return b
}

// number returns call's task number. A turn's tasks are numbered in call
// order however their goroutines are scheduled, so runs are reproducible.
func (b *taskBoard) number(ctx context.Context, call ToolCall) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if info, ok := CallFromContext(ctx); ok && info.Index < len(info.Batch) && info.Batch[info.Index].ID == call.ID {
		// A batch is planned once. A Loop or RunBatch marks each batch it
		// dispatches; a host's WithCall batch is known by its turn and its
		// calls, so a host that numbers turns loosely still gets each batch
		// planned.
		var key any = info.plan
		if info.plan == nil {
			k := strconv.Itoa(info.Turn)
			for _, c := range info.Batch {
				k += "\x00" + c.ID
			}
			key = k
		}
		if b.planned == nil || b.planKey != key {
			b.planKey, b.planned = key, map[int]int{}
			for i, c := range info.Batch {
				if b.names[c.Name] {
					b.planned[i] = b.next
					b.next++
				}
			}
		}
		if n, ok := b.planned[info.Index]; ok {
			return n
		}
	}
	n := b.next
	b.next++
	return n
}

// batchFolders returns the folders of the tasks of the turn being run.
func (b *taskBoard) batchFolders() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, n := range b.planned {
		out = append(out, path.Join("/", b.root, TasksDir, strconv.Itoa(n)))
	}
	return out
}

type slotKey struct{}

// taskSlot is one task between the caller's dispatch and the subagent's
// run.
type taskSlot struct {
	depth  int
	agent  string
	call   ToolCall
	req    TaskRequest
	number int
	folder string
	inputs []string
	// ws is the shared workspace and view the task's window on it; both
	// nil without a workspace.
	ws   afvfs.FS
	view afvfs.FS
	// grants are the inputs of the tasks above this one, by folder
	// (TaskInterrupt.Grants).
	grants map[string][]string

	mu  sync.Mutex
	res Result
	// used records the calls the task's code makes.
	used toolUses
}

// slotFor returns the slot the caller one level up made for this run.
func slotFor(ctx context.Context) *taskSlot {
	s, _ := ctx.Value(slotKey{}).(*taskSlot)
	if s == nil || s.depth != depthOf(ctx)-1 {
		return nil
	}
	return s
}

// attach gives the task its folder and a view scoped to it on parent,
// the workspace as the caller sees it, with inputs readable. ws is the
// workspace the task's own files are written through. Inputs may not be
// the root, a tasks folder or above, the task's own folder, or a folder
// of a task in busy, those of the turn still running.
func (s *taskSlot) attach(ctx context.Context, parent, ws afvfs.FS, folder string, inputs, busy []string) error {
	s.ws, s.folder = ws, folder
	s.inputs = nil
	tasksDir := path.Dir(folder)
	for _, in := range inputs {
		p, err := afvfs.Clean(in)
		if err != nil {
			return fmt.Errorf("input %q: %w", in, err)
		}
		switch {
		case afvfs.Within(tasksDir, p):
			return fmt.Errorf("input %s: name files or an earlier task's folder, not the whole workspace or every task", p)
		case afvfs.Within(p, folder):
			return fmt.Errorf("input %s: that is the task's own folder", p)
		}
		for _, f := range busy {
			if f != folder && (afvfs.Within(p, f) || afvfs.Within(f, p)) {
				return fmt.Errorf("input %s: %s belongs to a task still running in this turn", p, f)
			}
		}
		if _, err := parent.Stat(ctx, p); err != nil {
			return fmt.Errorf("input %s: %w", p, err)
		}
		s.inputs = append(s.inputs, p)
	}
	s.view = &afvfs.View{FS: parent, Dir: folder, Readable: s.inputs, Private: []string{tasksDir}}
	return nil
}

// ancestors returns ws as a task in folder sees it through the tasks above
// it, such as /tasks/1 for /tasks/1/tasks/2: each hides its siblings, but
// for the inputs grants gives it.
func ancestors(ws afvfs.FS, folder string, grants map[string][]string) afvfs.FS {
	parts := strings.Split(strings.Trim(folder, "/"), "/")
	cur := ""
	for i, el := range parts[:len(parts)-1] {
		cur += "/" + el
		if _, err := strconv.Atoi(el); err == nil && i > 0 && parts[i-1] == strings.TrimPrefix(TasksDir, "/") {
			ws = &afvfs.View{FS: ws, Dir: cur, Readable: grants[cur], Private: []string{path.Dir(cur)}}
		}
	}
	return ws
}

// files lists the files the task wrote: those in its folder, besides
// task.md and result.md.
func (s *taskSlot) files(ctx context.Context) []string {
	if s.ws == nil {
		return nil
	}
	var out []string
	_ = afvfs.Walk(context.WithoutCancel(ctx), s.ws, s.folder, func(i afvfs.Info) error {
		if i.Path != path.Join(s.folder, TaskFile) && i.Path != path.Join(s.folder, ResultFile) {
			out = append(out, i.Path)
		}
		return nil
	})
	return out
}

// DispatchTask runs a subagent task for the tool call call, with fn, the
// subagent's AsTool func or any func of that type. Generated agents call
// it for the subagents named in their .tools.
//
// Without a workspace it returns fn's answer and error as they are. With
// one (WithWorkspace), the task gets the folder /tasks/<n>/, task.md holds
// its text and result.md its answer, and the result is the TaskEnvelope's
// JSON, or a *TaskError carrying it when the task failed. A task's
// *TaskInterrupt is returned as is: it interrupts the caller's run.
func DispatchTask(ctx context.Context, call ToolCall, agent string, req TaskRequest, fn func(ctx context.Context, task string) (string, error)) (string, error) {
	if fn == nil {
		return "", fmt.Errorf("the %s agent is not set up", agent)
	}
	slot := &taskSlot{depth: depthOf(ctx), agent: agent, call: call, req: req}
	if t := TaskFromContext(ctx); t != nil {
		// The task inherits what the views of the tasks above it grant.
		slot.grants = t.grants
	}
	b := boardAt(ctx)
	if b == nil {
		if len(req.Inputs) > 0 {
			return "", errors.New("this run has no workspace to read inputs from; leave inputs out")
		}
		answer, err := fn(context.WithValue(ctx, slotKey{}, slot), req.Task)
		if ti, ok := interruption(ctx, err); ok {
			return "", ti
		}
		return answer, err
	}
	slot.number = b.number(ctx, call)
	folder := path.Join("/", b.root, TasksDir, strconv.Itoa(slot.number))
	err := slot.attach(ctx, b.ws, b.ws, folder, req.Inputs, b.batchFolders())
	if err == nil {
		err = b.ws.WriteFile(ctx, path.Join(folder, TaskFile), []byte(taskText(req, slot.inputs)))
	}
	var answer string
	if err == nil {
		answer, err = fn(context.WithValue(ctx, slotKey{}, slot), req.Task)
		if ti, ok := interruption(ctx, err); ok {
			return "", ti
		}
	}
	env := slot.finish(ctx, answer, err)
	if env.failed() {
		return "", &TaskError{Envelope: env, Err: err}
	}
	return env.JSON(), nil
}

// interruption sorts a task's *TaskInterrupt: it is returned as is when
// the caller's Loop has ResumableTasks; otherwise it becomes a TaskError
// whose envelope is TaskNeedsApproval, which answers the call, so the
// caller's conversation never holds an unanswered call.
func interruption(ctx context.Context, err error) (error, bool) {
	var ti *TaskInterrupt
	if !errors.As(err, &ti) {
		return nil, false
	}
	if info, ok := CallFromContext(ctx); ok && info.ResumableTasks {
		return err, true
	}
	return &TaskError{Envelope: ti.envelope(TaskNeedsApproval, ti.Reason), Interrupt: ti}, true
}

// taskText is task.md: the task, and its inputs.
func taskText(req TaskRequest, inputs []string) string {
	if len(inputs) == 0 {
		return req.Task
	}
	return req.Task + "\n\nInputs:\n- " + strings.Join(inputs, "\n- ") + "\n"
}

// finish writes result.md and returns the task's envelope.
func (s *taskSlot) finish(ctx context.Context, answer string, err error) TaskEnvelope {
	s.mu.Lock()
	res := s.res
	s.mu.Unlock()
	env := TaskEnvelope{Task: s.number, Label: s.req.Label, Agent: s.agent, Status: TaskDone}
	switch {
	case res.StopReason != "" || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		env.Status = TaskInterrupted
	case err != nil:
		env.Status = TaskFailed
	case res.OutOfTurns || res.OutOfToolCalls:
		env.Status = TaskPartial
	}
	if err != nil {
		env.Error = bound(err.Error(), taskErrorBytes)
	}
	if answer != "" && s.ws != nil {
		p := path.Join(s.folder, ResultFile)
		if werr := s.ws.WriteFile(context.WithoutCancel(ctx), p, []byte(answer)); werr == nil {
			env.Result = p
		} else if env.Error == "" {
			env.Error = bound("result.md: "+werr.Error(), taskErrorBytes)
		}
	}
	excerpt, _, end := afvfs.Excerpt(answer, 0, TaskAnswerBytes)
	env.Answer, env.AnswerTruncated = excerpt, end < len(answer)
	if env.AnswerTruncated && env.Result == "" && !env.failed() {
		// The rest of the answer is lost with result.md: the caller can't
		// take the task as done.
		env.Status = TaskFailed
		if env.Error == "" {
			env.Error = "result.md: the whole answer could not be saved"
		}
	}
	env.Files = s.files(ctx)
	env.ToolsUsed, env.MoreToolsUsed = toolsUsed(res.Messages, s.used.snapshot())
	return env
}

// toolsUsed summarizes the tool calls of a conversation from its
// messages, each followed by the calls recorded under it (RecordToolUse),
// and then the recorded calls of no call.
func toolsUsed(messages []Message, used map[string][]TaskToolUse) ([]TaskToolUse, int) {
	results := map[string]Message{}
	for _, m := range messages {
		if m.Role == Tool {
			results[m.ToolCallID] = m
		}
	}
	var out []TaskToolUse
	more := 0
	add := func(u TaskToolUse) {
		if len(out) == TaskToolsUsed {
			more++
			return
		}
		out = append(out, u)
	}
	for _, m := range messages {
		if m.Role != Assistant {
			continue
		}
		for _, c := range m.ToolCalls {
			u := TaskToolUse{Name: c.Name}
			switch r, ok := results[c.ID]; {
			case !ok:
				u.Error = "no result"
			case r.IsError:
				u.Error = bound(r.Content, taskErrorBytes)
			default:
				u.OK = true
			}
			add(u)
			for _, inner := range used[c.ID] {
				inner.Via = c.Name
				add(inner)
			}
		}
	}
	for _, inner := range used[""] {
		add(inner)
	}
	return out, more
}

// toolUses records the calls a task's code makes, by the task's call that
// made them ("" for none).
type toolUses struct {
	mu   sync.Mutex
	byID map[string][]TaskToolUse
}

func (u *toolUses) record(id string, use TaskToolUse) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byID == nil {
		u.byID = map[string][]TaskToolUse{}
	}
	u.byID[id] = append(u.byID[id], use)
}

func (u *toolUses) snapshot() map[string][]TaskToolUse {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make(map[string][]TaskToolUse, len(u.byID))
	for k, v := range u.byID {
		out[k] = append([]TaskToolUse(nil), v...)
	}
	return out
}

func bound(s string, n int) string {
	excerpt, _, end := afvfs.Excerpt(s, 0, n)
	if end < len(s) {
		return excerpt + "…"
	}
	return excerpt
}

// Subtask is one run of an agent as a task: what generated AsTool and
// ResumeTask funcs pass to RunSubtask and ResumeSubtask.
type Subtask struct {
	// Agent is the agent's name.
	Agent string
	// Task is the model's task, the run's user message.
	Task string
	// Available are the host tools the task may use (AdditionalTools),
	// narrowed by Allow and then Select.
	Available []ToolSpec
	Allow     func(ctx context.Context, tool string) bool
	// Select, when set, picks the task's tools from Available, such as the
	// ones most relevant to the task. It may only narrow them; their order
	// is kept for System.
	Select func(ctx context.Context, task string, available []ToolSpec) ([]ToolSpec, error)
	// HideSelected keeps the selected tools out of the model's tool list:
	// they reach System and TaskInfo only, for a code tool to call through
	// TaskInfo.Dispatch.
	HideSelected bool
	// Dispatch runs a selected tool for TaskInfo.Dispatch: the agent's
	// DispatchAdditional.
	Dispatch func(ctx context.Context, call ToolCall) (string, error)
	// System renders the task's system prompt from the task and its
	// selected tools; nil means none.
	System func(ctx context.Context, task string, tools []ToolSpec) (string, error)
	// Run runs the agent with the system prompt, the tools to offer the
	// model besides its declared ones, and the conversation, and returns
	// its result and answer (an output's JSON for a .returns agent).
	Run func(ctx context.Context, system string, tools []ToolSpec, messages []Message) (Result, string, error)
}

// RunSubtask runs s, one level of subagents deeper (Nest): it selects the
// task's tools, renders its system prompt, and runs it with the task as
// the user's message, in the task's folder when the caller has a
// workspace. A run that is interrupted or deferred, or stopped with calls
// unanswered, returns a *TaskInterrupt.
func RunSubtask(ctx context.Context, s Subtask) (string, error) {
	ctx, err := Nest(ctx)
	if err != nil {
		return "", err
	}
	slot := slotFor(ctx)
	if slot == nil {
		slot = &taskSlot{depth: depthOf(ctx) - 1, agent: s.Agent, req: TaskRequest{Task: s.Task}}
	}
	available := make([]ToolSpec, 0, len(s.Available))
	for _, t := range s.Available {
		if s.Allow == nil || s.Allow(ctx, t.Name) {
			available = append(available, t)
		}
	}
	tools := available
	if s.Select != nil {
		picked, err := s.Select(ctx, s.Task, append([]ToolSpec(nil), available...))
		if err != nil {
			return "", fmt.Errorf("selecting the task's tools: %w", err)
		}
		if tools, err = narrow(available, picked); err != nil {
			return "", err
		}
	}
	ctx = slot.context(ctx, s, tools)
	system := ""
	if s.System != nil {
		if system, err = s.System(ctx, s.Task, append([]ToolSpec(nil), tools...)); err != nil {
			return "", fmt.Errorf("building the task's system prompt: %w", err)
		}
	}
	return slot.run(ctx, s, system, tools, []Message{{Role: User, Content: s.Task}})
}

// narrow returns the available tools picked names, in picked's order.
func narrow(available, picked []ToolSpec) ([]ToolSpec, error) {
	byName := make(map[string]ToolSpec, len(available))
	for _, t := range available {
		byName[t.Name] = t
	}
	seen := map[string]bool{}
	out := make([]ToolSpec, 0, len(picked))
	for _, p := range picked {
		t, ok := byName[p.Name]
		switch {
		case !ok:
			return nil, fmt.Errorf("SelectTools picked %q, which is not an available tool", p.Name)
		case seen[p.Name]:
			return nil, fmt.Errorf("SelectTools picked %q twice", p.Name)
		}
		seen[p.Name] = true
		out = append(out, t)
	}
	return out, nil
}

// context returns ctx with the task's TaskInfo and workspace view.
func (s *taskSlot) context(ctx context.Context, sub Subtask, tools []ToolSpec) context.Context {
	folder := s.folder
	if folder == "" {
		// A task without a folder of its own works in its caller's.
		if t := TaskFromContext(ctx); t != nil {
			folder = t.Folder
		}
	}
	info := &TaskInfo{Agent: sub.Agent, Task: s.req.Task, Label: s.req.Label, Number: s.number, Folder: folder, Inputs: s.inputs, Tools: tools, dispatch: sub.Dispatch, used: &s.used, grants: s.grants}
	if s.view != nil && len(s.inputs) > 0 {
		// The task's view grants its inputs to the tasks it starts too.
		info.grants = maps.Clone(s.grants)
		if info.grants == nil {
			info.grants = map[string][]string{}
		}
		info.grants[s.folder] = slices.Clone(s.inputs)
	}
	ctx = context.WithValue(ctx, taskInfoKey{}, info)
	if s.view != nil {
		ctx = afvfs.WithFS(ctx, s.view)
	}
	return ctx
}

// run runs the task's agent and records its result for the envelope.
func (s *taskSlot) run(ctx context.Context, sub Subtask, system string, tools []ToolSpec, messages []Message) (string, error) {
	offered := tools
	if sub.HideSelected {
		offered = nil
	}
	// Record the computer the task runs on, its own included (such as a
	// .computer virtual agent's), to resume it there.
	runCtx, ranOn := afcomputer.RecordComputer(ctx)
	res, answer, err := sub.Run(runCtx, system, offered, messages)
	s.mu.Lock()
	s.res = res
	s.mu.Unlock()
	pending := Unanswered(res.Messages)
	if len(res.Interrupted) > 0 || errors.Is(err, ErrDeferred) || (res.StopReason != "" && len(pending) > 0) {
		if err == nil {
			err = &StopError{Reason: res.StopReason}
		}
		agent := sub.Agent
		if agent == "" {
			agent = s.agent
		}
		return "", &TaskInterrupt{
			Task: s.number, Folder: s.folder, Agent: agent, Label: s.req.Label,
			Call: s.call, Text: s.req.Task, Inputs: s.inputs,
			System: system, Tools: tools,
			Messages: res.Messages, Pending: pending, Usage: res.Usage,
			Files: s.files(ctx), Reason: err.Error(), Err: err, Workspace: s.ws, Computer: taskComputer(ranOn(), ctx), Depth: depthOf(ctx),
			Used: s.used.snapshot(), Grants: s.grants,
		}
	}
	if err != nil {
		return "", err
	}
	if res.StopReason != "" {
		return "", fmt.Errorf("agent stopped: %s", res.StopReason)
	}
	return answer, nil
}

// ResumeSubtask continues the task ti interrupted, with messages, ti's
// conversation once the host has answered every pending call (Answer). It
// reuses ti's system prompt, tools, folder and workspace as they are, and
// returns the tool message that answers ti.Call in the caller's
// conversation: the envelope's JSON with a workspace, the answer without.
// A task interrupted again returns a new *TaskInterrupt.
func ResumeSubtask(ctx context.Context, s Subtask, ti *TaskInterrupt, messages []Message) (Message, error) {
	if ti == nil {
		return Message{}, errors.New("afagent: no task to resume")
	}
	// messages continues ti's conversation: no call is unanswered, those
	// ti left pending included.
	pending := Unanswered(messages)
	answered := map[string]bool{}
	for _, m := range messages {
		if m.Role == Tool {
			answered[m.ToolCallID] = true
		}
	}
	for _, c := range ti.Pending {
		if !answered[c.ID] {
			pending = append(pending, c)
		}
	}
	if len(pending) > 0 {
		return Message{}, fmt.Errorf("afagent: answer every pending call before resuming the task: %s (%s) has no result", pending[0].ID, pending[0].Name)
	}
	// The task resumes on the computer it ran on. A recorder scope of its
	// own keeps that from reaching the recorder of a task this resume
	// runs inside.
	if ti.Computer != nil {
		ctx, _ = afcomputer.RecordComputer(ctx)
		ctx = afcomputer.WithComputer(ctx, ti.Computer)
	}
	// The task resumes as deep as it ran, so resuming grants no nesting.
	if ti.Depth-1 > depthOf(ctx) {
		ctx = context.WithValue(ctx, depthKey{}, ti.Depth-1)
	}
	ctx, err := Nest(ctx)
	if err != nil {
		return Message{}, err
	}
	slot := &taskSlot{depth: depthOf(ctx) - 1, agent: ti.Agent, call: ti.Call, number: ti.Task,
		req: TaskRequest{Task: ti.Text, Inputs: ti.Inputs, Label: ti.Label}, grants: ti.Grants}
	for id, uses := range ti.Used {
		for _, u := range uses {
			slot.used.record(id, u)
		}
	}
	ws, err := ti.workspace(ctx)
	if err != nil {
		return Message{}, err
	}
	if ws != nil {
		// Rebuilt from the folder, as after a JSON round trip: the tasks
		// above it hide their siblings, but for their inputs.
		if err := slot.attach(ctx, ancestors(ws, ti.Folder, ti.Grants), ws, ti.Folder, ti.Inputs, nil); err != nil {
			return Message{}, err
		}
	}
	if s.Agent == "" {
		s.Agent = ti.Agent
	}
	s.Task = ti.Text
	ctx = slot.context(ctx, s, ti.Tools)
	answer, err := slot.run(ctx, s, ti.System, ti.Tools, messages)
	var again *TaskInterrupt
	if errors.As(err, &again) {
		return Message{}, err
	}
	if ws == nil {
		if err != nil {
			return Message{Role: Tool, ToolCallID: ti.Call.ID, Content: err.Error(), IsError: true}, nil
		}
		return Message{Role: Tool, ToolCallID: ti.Call.ID, Content: answer}, nil
	}
	env := slot.finish(ctx, answer, err)
	return Message{Role: Tool, ToolCallID: ti.Call.ID, Content: env.JSON(), IsError: env.failed()}, nil
}

// Unanswered returns the tool calls of the conversation's last assistant
// message that no tool message answers, in call order: what a host must
// answer before a provider sees the conversation again.
func Unanswered(messages []Message) []ToolCall {
	k := lastAssistant(messages)
	if k < 0 {
		return nil
	}
	answered := map[string]bool{}
	for _, m := range messages[k+1:] {
		if m.Role == Tool {
			answered[m.ToolCallID] = true
		}
	}
	var out []ToolCall
	for _, c := range messages[k].ToolCalls {
		if !answered[c.ID] {
			out = append(out, c)
		}
	}
	return out
}

func lastAssistant(messages []Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == Assistant {
			return i
		}
	}
	return -1
}

// Answer returns messages with results, tool messages for unanswered calls
// of the last assistant message, added. The batch's tool messages are put
// in call order, as providers expect, before any later messages. A result
// for a call that isn't unanswered is an error.
func Answer(messages []Message, results ...Message) ([]Message, error) {
	k := lastAssistant(messages)
	if k < 0 {
		return nil, errors.New("afagent: the conversation has no tool calls to answer")
	}
	pending := map[string]bool{}
	for _, c := range Unanswered(messages) {
		pending[c.ID] = true
	}
	byID := map[string]Message{}
	var rest []Message
	for _, m := range messages[k+1:] {
		if m.Role == Tool {
			byID[m.ToolCallID] = m
		} else {
			rest = append(rest, m)
		}
	}
	for _, r := range results {
		if !pending[r.ToolCallID] {
			return nil, fmt.Errorf("afagent: tool call %q is not waiting for a result", r.ToolCallID)
		}
		r.Role = Tool
		byID[r.ToolCallID] = r
		delete(pending, r.ToolCallID)
	}
	out := append([]Message(nil), messages[:k+1]...)
	for _, c := range messages[k].ToolCalls {
		if m, ok := byID[c.ID]; ok {
			out = append(out, m)
			delete(byID, c.ID)
		}
	}
	// Tool messages for calls of no batch stay where they were relative to
	// each other.
	for _, m := range messages[k+1:] {
		if _, ok := byID[m.ToolCallID]; ok && m.Role == Tool {
			out = append(out, m)
		}
	}
	return append(out, rest...), nil
}
