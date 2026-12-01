// Package afagent is the runtime for agents declared with .agent in .af
// files: a provider-neutral model interface and the tool-calling loop.
//
// The loop sends the conversation to a Model, runs the tool calls the model
// asks for through a dispatcher, feeds the results back, and stops when the
// model answers without calling a tool. The package has no dependencies;
// adapters for provider SDKs implement Model.
package afagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Role is who wrote a message.
type Role string

const (
	User      Role = "user"
	Assistant Role = "assistant"
	// Tool messages carry a tool call's result back to the model.
	Tool Role = "tool"
)

// PartKind is the kind of content in a multimodal Part.
type PartKind string

const (
	PartText  PartKind = "text"
	PartImage PartKind = "image"
	PartFile  PartKind = "file"
)

// Part is one piece of multimodal content in a Message: text, an image, or a
// file such as a PDF. Messages that carry only text leave Parts nil and use
// Content. EstimatedTokens, when positive, lets callers that know a file or
// image's model-input size (such as a parsed PDF page count) override default
// compaction heuristics.
type Part struct {
	Kind            PartKind `json:"kind"`
	Text            string   `json:"text,omitempty"`
	URL             string   `json:"url,omitempty"`
	Data            []byte   `json:"data,omitempty"`
	MIMEType        string   `json:"mime_type,omitempty"`
	Filename        string   `json:"filename,omitempty"`
	EstimatedTokens int      `json:"estimated_tokens,omitempty"`
}

// Message is one message of a conversation.
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content,omitempty"`
	// Parts carries multimodal content (text, images, files) alongside or in
	// place of Content. Providers that support multimodal messages send Parts;
	// text-only messages leave Parts nil.
	Parts []Part `json:"parts,omitempty"`
	// ToolCalls are the calls an assistant message asks for.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID is the call a tool message answers, and IsError marks a
	// failed call.
	ToolCallID string `json:"tool_call_id,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	// Native is the provider's own encoding of an assistant message. Its
	// adapter sends it back as is, keeping what Message can't express,
	// such as thinking blocks; other providers ignore it.
	Native *Native `json:"native,omitempty"`
	// Source says who wrote a user message the user didn't, such as
	// SourceLoop, so a transcript shown to the user can leave it out. The
	// model sees it as any user message.
	Source string `json:"source,omitempty"`
}

// SourceLoop is the Source of the loop's own messages, such as asking the
// model again after Check rejected its answer.
const SourceLoop = "loop"

// Native is a message as a provider encodes it.
type Native struct {
	Provider string          `json:"provider"`
	Data     json.RawMessage `json:"data"`
}

// ToolCall is a model's request to run a tool.
type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Arguments is the JSON the model sent.
	Arguments string `json:"arguments"`
}

// ToolSpec describes a tool to the model.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// Request is one model call.
type Request struct {
	System   string
	Messages []Message
	Tools    []ToolSpec
	// Output, when set, is the JSON the final answer must be. Adapters
	// pass it as the provider's structured output format; the model may
	// still call tools before answering.
	Output *OutputSpec
	// NoToolCalls means the model must answer this turn without calling a
	// tool. Adapters still send Tools, with tool choice none: providers
	// reject a conversation holding tool calls when no tools are defined.
	NoToolCalls bool
	// PromptCacheKey, when set, names a stable prompt-cache bucket for
	// providers that route cache affinity by key. Providers that do not use
	// cache keys ignore it.
	PromptCacheKey string
	// OnText, when set, receives the answer's text as the model writes
	// it. Adapters that stream call it; others may never call it. Call it
	// from one goroutine at a time, in the order of the text, and only
	// before Complete returns: text after that is dropped.
	OnText func(text string)
	// OnReasoning, when set, receives the model's reasoning, or a summary
	// of it, as the model writes it, for adapters that stream it. It is
	// not the answer. The same rules as OnText apply.
	OnReasoning func(text string)
	// OnReasoningDone, when set, is called when a streamed reasoning block
	// finishes, for adapters that distinguish reasoning block boundaries.
	OnReasoningDone func()
	// OnToolCallDelta, when set, receives streamed tool-call argument chunks
	// as the model writes them (id and name may be empty on follow-up deltas
	// depending on the provider). The same rules as OnText apply.
	OnToolCallDelta func(id, name, argsDelta string)
	// OnToolCallDone, when set, is called when a streamed tool call finishes
	// accumulating its arguments.
	OnToolCallDone func(id, name string)
}

// OutputSpec describes a structured final answer.
type OutputSpec struct {
	Name        string
	Description string
	// Schema is a JSON Schema for the final answer. By default adapters request
	// strict adherence (every property required, additionalProperties false);
	// set NonStrict for open schemas or schemas with optional fields.
	Schema    json.RawMessage
	NonStrict bool
}

// Usage counts the tokens of model calls.
type Usage struct {
	// InputTokens counts all input tokens, CachedInputTokens the ones
	// read from the provider's prompt cache, and CacheCreationInputTokens the
	// ones written to the prompt cache where reported by the provider.
	InputTokens              int `json:"input_tokens"`
	CachedInputTokens        int `json:"cached_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	OutputTokens             int `json:"output_tokens"`
	// ReasoningTokens counts internal reasoning/thinking tokens where reported
	// by the provider (typically a subset of OutputTokens).
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

func (u *Usage) add(o Usage) {
	u.InputTokens += o.InputTokens
	u.CachedInputTokens += o.CachedInputTokens
	u.CacheCreationInputTokens += o.CacheCreationInputTokens
	u.OutputTokens += o.OutputTokens
	u.ReasoningTokens += o.ReasoningTokens
}

// Response is a model's answer: an assistant message.
type Response struct {
	Message Message
	Usage   Usage
	// FinishReason is the provider's stop/finish reason (such as "stop",
	// "tool_calls", or "end_turn") when reported.
	FinishReason string
}

// Model is a chat model that can call tools.
type Model interface {
	Complete(ctx context.Context, req Request) (Response, error)
}

// ModelError is a model call the provider answered with an HTTP error
// status. Adapters return it, so wrappers such as those in afmodel can
// tell a failure worth trying again (rate limited, overloaded) from one
// that isn't (a bad request).
type ModelError struct {
	Status int
	// RetryAfter is how long the provider asked to wait, or 0.
	RetryAfter time.Duration
	Err        error
}

func (e *ModelError) Error() string { return e.Err.Error() }

func (e *ModelError) Unwrap() error { return e.Err }

// duration is n units, saturating at the longest Duration instead of
// overflowing into a negative one.
func duration(n float64, unit time.Duration) time.Duration {
	if ns := n * float64(unit); ns < float64(math.MaxInt64) {
		return time.Duration(ns)
	}
	return math.MaxInt64
}

// RetryAfter reads how long a provider's response asks to wait before
// trying again: retry-after-ms, or Retry-After in seconds or as a date.
// It returns 0 when h says nothing usable.
func RetryAfter(h http.Header) time.Duration {
	if ms, err := strconv.ParseFloat(h.Get("Retry-After-Ms"), 64); err == nil && ms > 0 {
		return duration(ms, time.Millisecond)
	}
	v := h.Get("Retry-After")
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
		return duration(secs, time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}

// ModelFunc adapts a function to a Model.
type ModelFunc func(ctx context.Context, req Request) (Response, error)

func (f ModelFunc) Complete(ctx context.Context, req Request) (Response, error) { return f(ctx, req) }

// EventKind is what happened in the loop.
type EventKind string

const (
	// ModelResponded follows each model call.
	ModelResponded EventKind = "model_responded"
	// ToolCalled precedes running a tool, and ToolReturned follows it.
	ToolCalled   EventKind = "tool_called"
	ToolReturned EventKind = "tool_returned"
	// AnswerRejected follows a final answer that failed Check; Err says
	// why, and the model is asked again.
	AnswerRejected EventKind = "answer_rejected"
	// TextDelta carries text as the model writes it, in Text, when the
	// model streams. ModelResponded still follows with the whole message.
	// With Check set, a final answer's text is held until it passes, and
	// dropped if it fails: clients never see a rejected answer.
	TextDelta EventKind = "text_delta"
	// ReasoningDelta carries the model's reasoning, or a summary of it, in
	// Text, as the model writes it, when the adapter streams it. It is not
	// part of the answer.
	ReasoningDelta EventKind = "reasoning_delta"
	// ReasoningDone marks the end of a streamed reasoning block.
	ReasoningDone EventKind = "reasoning_done"
	// ToolCallDelta carries a streamed tool-call argument delta in Text, with
	// Call holding the call's ID and Name when available.
	ToolCallDelta EventKind = "tool_call_delta"
	// ToolCallDone marks the completion of a streamed tool call's arguments.
	ToolCallDone EventKind = "tool_call_done"
	// LoopBroken fires when MaxConsecutiveToolCalls detects a repeated
	// single-tool loop and withholds tools for a final synthesis turn.
	LoopBroken EventKind = "loop_broken"
)

// Event reports progress, for logs, metrics and streaming to a client.
type Event struct {
	Kind EventKind
	// Turn counts model calls from 1.
	Turn     int
	Response *Response
	Call     *ToolCall
	// Result, Deferred, and Err are a tool's outcome. Deferred is true when
	// DeferTool matched the call's error so the host can suspend and resume
	// without presenting the call as failed.
	Result   string
	Deferred bool
	// Text is a TextDelta's text.
	Text string
	Err  error
}

// Result is a finished run.
type Result struct {
	// Final is the model's last answer.
	Final string
	// Messages is the whole conversation, ending with the final answer.
	Messages []Message
	Turns    int
	Usage    Usage
	// OutOfTurns means the answer came on the last turn, with tools
	// withheld by AnswerOnLastTurn: the model may have stopped short of
	// what it meant to do.
	OutOfTurns bool
	// ToolCalls counts the tool calls run, and OutOfToolCalls means the
	// answer came with tools withheld because MaxToolCalls were run.
	ToolCalls      int
	OutOfToolCalls bool
	// Deferred holds tool calls left unanswered because DeferTool matched
	// their dispatch error. Result.Messages retains the assistant's call batch
	// and all completed results; the host must supply tool messages for every
	// deferred call before resuming the conversation.
	Deferred []ToolCall
	// StopReason is set when a hook (BeforeTurn, ToolsForTurn, BeforeTools,
	// AfterTools, or RecoverModelError) ended the run cleanly via Stop(reason).
	StopReason string
	// LoopBroken reports that MaxConsecutiveToolCalls broke a repeated-tool
	// loop during the run.
	LoopBroken bool
	// Interrupted holds the calls whose dispatch errors interrupted the run
	// (InterruptTool matched them, or they were subagent tasks that ended in
	// a *TaskInterrupt), in call order. They and any calls never started have
	// no tool message in Messages; Unanswered lists them all.
	Interrupted []ToolCall
}

// StopError ends Loop.Run cleanly (returning a nil error) with
// Result.StopReason set to Reason. Hooks such as AfterTools or BeforeTurn
// return Stop("steered"), Stop("view"), or Stop("awaiting_approval") to
// conclude a run normally after recording completed work.
type StopError struct {
	Reason string
}

func (e *StopError) Error() string {
	if e.Reason == "" {
		return "afagent: loop stopped"
	}
	return "afagent: loop stopped: " + e.Reason
}

// Stop returns a *StopError that ends Loop.Run cleanly with Result.StopReason
// set to reason.
func Stop(reason string) error {
	return &StopError{Reason: reason}
}

// ModelRecovery directs Loop.Run after a failed Model.Complete call when
// RecoverModelError is set.
type ModelRecovery struct {
	// Retry re-runs the turn when true.
	Retry bool
	// Messages replaces the conversation before retrying when non-nil.
	Messages []Message
	// ForceNoTools withholds tools on the retried turn.
	ForceNoTools bool
	// CountTurn keeps the failed call counted against MaxTurns instead of
	// refunding the turn.
	CountTurn bool
}

// ErrDeferred means one or more tool calls in the batch were deferred by
// DeferTool. Result.Deferred lists the unanswered calls and Result.Messages
// holds the conversation to resume once the host resolves them.
var ErrDeferred = errors.New("afagent: one or more tool calls were deferred")

// AnswerFeedback is an error Check may return to send a custom follow-up
// message to the model instead of the default rejection wrapper. When
// NoToolCalls is true, the retry turn withholds tools; when ExtraTurn is true
// and the run is on its last turn, one extra turn is granted for that retry
// (at most once per run).
type AnswerFeedback struct {
	Message     string
	NoToolCalls bool
	ExtraTurn   bool
}

func (f *AnswerFeedback) Error() string { return f.Message }

// Model adapters wrap these errors for answers the loop can't use.
var (
	// ErrTruncated means the answer hit the output token limit or the
	// context window, so its text or tool calls may be cut off.
	ErrTruncated = errors.New("afagent: the model's answer was cut off")
	// ErrRefused means the model declined to answer.
	ErrRefused = errors.New("afagent: the model refused")
)

// Messenger carries messages between agents: what the built-in
// send_message and list_agents tools call. afthread.Messenger is one.
type Messenger interface {
	// Send delivers text to the agent named to and returns what the
	// sender is told.
	Send(ctx context.Context, to, text string) (string, error)
	// List returns the agents the sender may message.
	List(ctx context.Context) (string, error)
}

// ErrMaxTurns means the model kept calling tools, or giving answers Check
// rejected, for MaxTurns model calls. After a rejected last answer the
// error also wraps Check's. With AnswerOnLastTurn, only a rejected last
// answer, or tool calls the model made anyway, end the loop with it.
var ErrMaxTurns = errors.New("afagent: the agent did not finish within its turn limit")

// MaxDepth is how deep subagents may nest: an agent calling an agent
// calling an agent, and so on.
const MaxDepth = 8

// ErrMaxDepth means subagents nested deeper than MaxDepth, as agents that
// delegate to each other would.
var ErrMaxDepth = errors.New("afagent: subagents nest too deep")

type depthKey struct{}

// Nest returns ctx one subagent deeper, or ErrMaxDepth past MaxDepth. An
// agent run as another agent's tool calls it first.
func Nest(ctx context.Context) (context.Context, error) {
	d, _ := ctx.Value(depthKey{}).(int)
	if d >= MaxDepth {
		return ctx, fmt.Errorf("%w: %d levels", ErrMaxDepth, d)
	}
	return context.WithValue(ctx, depthKey{}, d+1), nil
}

type eventsKey struct{}

// observer is a WithEvents or WithStream func, for the loops at its
// depth.
type observer struct {
	depth int
	fn    func(Event)
	// text is whether fn wants streamed text and reasoning.
	text bool
}

// WithEvents returns ctx with fn also seeing the events of the loops run
// with it: model responses, tool calls and results, and rejected answers.
// Streamed text and reasoning are left out, so adapters needn't stream for
// it. Subagents nested in those loops (see Nest) are runs of their own,
// which fn doesn't see. A store recording runs uses it, so the agents it
// runs need no wiring. Like OnEvent, fn must be safe for concurrent use.
func WithEvents(ctx context.Context, fn func(Event)) context.Context {
	return withObserver(ctx, fn, false)
}

// WithStream is WithEvents with streamed text and reasoning too, for
// streaming a run to a client: adapters stream for it.
func WithStream(ctx context.Context, fn func(Event)) context.Context {
	return withObserver(ctx, fn, true)
}

func withObserver(ctx context.Context, fn func(Event), text bool) context.Context {
	d, _ := ctx.Value(depthKey{}).(int)
	obs, _ := ctx.Value(eventsKey{}).([]observer)
	return context.WithValue(ctx, eventsKey{}, append(obs[:len(obs):len(obs)], observer{depth: d, fn: fn, text: text}))
}

// observers returns the WithEvents and WithStream funcs for a loop run
// with ctx.
func observers(ctx context.Context) []observer {
	d, _ := ctx.Value(depthKey{}).(int)
	obs, _ := ctx.Value(eventsKey{}).([]observer)
	var out []observer
	for _, o := range obs {
		if o.depth == d {
			out = append(out, o)
		}
	}
	return out
}

// ErrLoopBroken means MaxConsecutiveToolCalls caught the model repeating
// the same tool call and StopOnLoopBreak ended the run.
var ErrLoopBroken = errors.New("afagent: the agent repeated the same tool call")

// CallInfo is where a tool call sits in its turn, for a dispatcher that
// needs it: CallFromContext returns it.
type CallInfo struct {
	Turn int
	// Index is the call's position in Batch.
	Index int
	// Batch is the turn's calls that are dispatched, in the model's order.
	// Calls ValidateToolCall or MaxToolCalls refused are left out.
	Batch []ToolCall
	// ResumableTasks is the Loop's: whether a subagent task's interruption
	// may end the run (see DispatchTask).
	ResumableTasks bool
	// plan identifies the batch for task numbering when a Loop or RunBatch
	// dispatches it, so two batches never share task folders even with the
	// same turn and call IDs. A host's WithCall leaves it nil, and its
	// batches are told apart by turn and call IDs.
	plan *batchPlan
}

// batchPlan identifies one dispatch of a batch. It is not zero-sized, so
// pointers to distinct plans never compare equal.
type batchPlan struct{ _ byte }

// WithCall returns ctx with info, for a host that dispatches a batch's
// calls itself rather than through RunBatch: DispatchTask numbers tasks
// from it.
func WithCall(ctx context.Context, info CallInfo) context.Context {
	return context.WithValue(ctx, callKey{}, info)
}

// StopPaused is the Result.StopReason of a run that PauseRun stopped.
const StopPaused = "paused"

type pauseKey struct{}

// pause is a run's pause scope.
type pause struct {
	mu     sync.Mutex
	reason string
	set    bool
}

// WithPause returns ctx with a pause scope for a run, the tasks it starts
// included, unless ctx already has one. Loop.Run and RunBatch make one
// themselves; a host with its own model loop makes one per turn.
func WithPause(ctx context.Context) context.Context {
	if _, ok := ctx.Value(pauseKey{}).(*pause); ok {
		return ctx
	}
	return context.WithValue(ctx, pauseKey{}, &pause{})
}

// PauseRun pauses the run of ctx's pause scope, such as when one task
// shows the user an approval card: every agent loop in the scope, the
// sibling tasks' included, stops before its next model call with
// StopReason StopPaused, and a task stopped so is "interrupted". Calls
// already running finish. It reports whether ctx has a scope.
func PauseRun(ctx context.Context, reason string) bool {
	p, ok := ctx.Value(pauseKey{}).(*pause)
	if !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.set {
		p.set, p.reason = true, reason
	}
	return true
}

// Paused returns the reason ctx's run was paused, if it was.
func Paused(ctx context.Context) (string, bool) {
	p, ok := ctx.Value(pauseKey{}).(*pause)
	if !ok {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reason, p.set
}

// StopAwaitingApproval is the Result.StopReason of a run that ended after
// a batch in which a subagent task waited for its host, such as for a
// user's approval (TaskNeedsApproval).
const StopAwaitingApproval = "awaiting_approval"

type callKey struct{}

// CallFromContext returns the CallInfo of the tool call a Loop is
// dispatching with ctx.
func CallFromContext(ctx context.Context) (CallInfo, bool) {
	c, ok := ctx.Value(callKey{}).(CallInfo)
	return c, ok
}

// ErrMaxToolCalls means the model kept calling tools after MaxToolCalls
// were run, when the tools were withheld.
var ErrMaxToolCalls = errors.New("afagent: the agent called tools beyond its tool-call limit")

// DefaultMaxTurns bounds a loop whose MaxTurns is 0.
const DefaultMaxTurns = 10

// Loop runs a tool-calling agent.
type Loop struct {
	Model  Model
	System string
	Tools  []ToolSpec
	// Dispatch runs one tool call. An error goes back to the model as a
	// failed result, so it can recover; it does not stop the loop.
	Dispatch func(ctx context.Context, call ToolCall) (string, error)
	// InterruptTool, when set, classifies a dispatch error that must end the
	// run immediately instead of becoming a tool result. Calls run sequentially
	// in this mode, even when Concurrency is higher: no later call may start
	// after an interruption, except within a group of ConcurrentCall calls.
	// The returned conversation retains the assistant's full call batch and
	// completed results, but has no result for the interrupted or unstarted
	// calls (Result.Interrupted, Unanswered). The host must resolve all
	// outstanding calls before passing that conversation to a provider again.
	// A subagent task's result (*TaskError) never interrupts; see
	// ResumableTasks for a task's own interruption.
	InterruptTool func(error) bool
	// DeferTool, when set, classifies a dispatch error that leaves the call
	// unanswered for later resolution (such as human approval) while still
	// processing the rest of the turn's batch so sibling calls can run or
	// defer together. Calls run sequentially in this mode. After the batch
	// finishes, if any call was deferred, Run stops without calling the model
	// again and returns Result (with Deferred populated) and ErrDeferred.
	DeferTool func(error) bool
	// CountToolCall, when set, reports whether a call counts against
	// MaxToolCalls. Calls returning false (such as internal workspace readers)
	// are not refused when MaxToolCalls is reached and do not increment
	// Result.ToolCalls. Nil counts every call.
	CountToolCall func(ToolCall) bool
	// FormatToolError, when set, formats recoverable tool dispatch errors into
	// the Tool message content sent back to the model (default err.Error()).
	// ToolReturned.Err and Message.IsError remain set.
	FormatToolError func(error) string
	// Output, when set, asks the model for a structured final answer.
	Output *OutputSpec
	// Check, when set, vets a final answer. If it fails, the error goes
	// back to the model as a user message and the loop goes on, within
	// MaxTurns. Returning *AnswerFeedback sends its message verbatim and can
	// optionally withhold tools or grant one extra turn for the retry.
	Check func(answer string) error
	// MaxTurns bounds the model calls; 0 means DefaultMaxTurns.
	MaxTurns int
	// BeforeTurn, when set, is called before each model call with the
	// turn about to start (1 for the first) and the conversation so far.
	// The messages it returns are the conversation from then on, so it
	// can compact a long one, or add messages that arrived during the run.
	// Its error ends the run.
	BeforeTurn func(ctx context.Context, turn int, messages []Message) ([]Message, error)
	// BeforeTools can stop a tool batch after the model's response and usage
	// have been recorded, before any call starts. It is not called for a final
	// answer or for calls the loop has already refused. On error, Result keeps
	// the response and usage; the host must resolve its unanswered calls before
	// resuming the conversation.
	BeforeTools func(ctx context.Context, turn int, response Response, usage Usage) error
	// AfterTools, when set, runs after a tool batch completes without
	// interruption or deferral, before the next turn. It may append follow-up
	// messages (such as attached files or screenshots produced by tools) or
	// adjust the conversation. Its error ends the run.
	AfterTools func(ctx context.Context, turn int, messages []Message) ([]Message, error)
	// MaxToolCalls, when above 0, bounds the tool calls of a run. Calls a
	// turn makes beyond it are refused, and later turns withhold the
	// tools, so the model answers with what it has; Result.OutOfToolCalls
	// reports such an answer.
	MaxToolCalls int
	// AnswerOnLastTurn withholds the tools on the last turn, so the model
	// answers with what it has instead of the loop ending in ErrMaxTurns.
	// Result.OutOfTurns reports such an answer.
	AnswerOnLastTurn bool
	// LastTurnMessage, ToolLimitMessage, and ToolLimitResult optionally
	// customize the SourceLoop messages appended when AnswerOnLastTurn or
	// MaxToolCalls withholds tools and the error text for over-limit calls.
	LastTurnMessage  string
	ToolLimitMessage string
	ToolLimitResult  string
	// ToolsForTurn, when set, resolves the tools offered for each turn (after
	// BeforeTurn), replacing Loop.Tools for that turn. Returning Stop(reason)
	// ends the run cleanly with Result.StopReason set.
	ToolsForTurn func(ctx context.Context, turn int, messages []Message) ([]ToolSpec, error)
	// OmitToolsWhenNoToolCalls clears Request.Tools instead of keeping them
	// alongside Request.NoToolCalls on synthesis turns where tools are
	// withheld.
	OmitToolsWhenNoToolCalls bool
	// ValidateToolCall, when set, checks each tool call before Dispatch and
	// before counting against MaxToolCalls. A non-nil error returns a failed
	// Tool message formatted with FormatToolError without running Dispatch,
	// while valid sibling calls still run.
	ValidateToolCall func(ctx context.Context, call ToolCall) error
	// MaxConsecutiveToolCalls, when above 0, breaks repeated single-tool call
	// loops (identical tool name and arguments for this many consecutive
	// turns): the repeated call is not dispatched, synthetic tool error and
	// LoopBreakMessage prompts are appended, and the next turn withholds tools
	// to synthesize a final answer.
	MaxConsecutiveToolCalls int
	// LoopBreakMessage and LoopBreakResult optionally customize the SourceLoop
	// user prompt and tool-result error text used when MaxConsecutiveToolCalls
	// breaks a loop.
	LoopBreakMessage string
	LoopBreakResult  string
	// RecoverModelError, when set, inspects a failed Model.Complete call
	// (when ctx is still active) and may direct the loop to retry (for
	// example after lowering reasoning effort on ErrTruncated, compacting on a
	// context-window rejection, or feeding back a provider tool-call validation
	// error). Returning Stop(reason) ends the run cleanly.
	RecoverModelError func(ctx context.Context, turn int, req Request, resp Response, err error) (ModelRecovery, error)
	// PromptCacheKey, when set, is passed on every Request.PromptCacheKey.
	PromptCacheKey string
	// Concurrency is how many tool calls of one turn run at once; 0 or 1
	// runs them in order.
	Concurrency int
	// ConcurrentCall and ConcurrentLimit run calls such as subagent tasks
	// together. With ConcurrentLimit above 1, consecutive calls
	// ConcurrentCall reports run as a group, at most ConcurrentLimit at
	// once, even when InterruptTool or DeferTool keep other calls
	// sequential or Concurrency is 0 or 1. A ConcurrentLimit of 0 takes
	// Concurrency as the limit. Every call of a group runs to its
	// end: an interruption or deferral of one doesn't stop its siblings, and
	// calls after the group don't start after an interruption. Results are
	// in call order. With Concurrency above 1 and neither InterruptTool nor
	// DeferTool set, every call already runs at once, and ConcurrentLimit
	// above 0 further caps the ConcurrentCall ones.
	ConcurrentCall  func(ToolCall) bool
	ConcurrentLimit int
	// ResumableTasks lets a subagent task's interruption (its InterruptTool
	// or DeferTool matched, or a hook stopped it with calls unanswered) end
	// the run with a *TaskInterrupt, leaving the task's call unanswered for
	// the host to resume (ResumeSubtask). Without it, the task's call is
	// answered with a TaskNeedsApproval envelope, the batch's other calls
	// run on, and the run ends after the batch with StopReason
	// StopAwaitingApproval and no unanswered call.
	ResumableTasks bool
	// StopOnLoopBreak ends the run with ErrLoopBroken when
	// MaxConsecutiveToolCalls catches a loop, instead of withholding tools
	// for a synthesis turn. The repeated call still gets LoopBreakResult, so
	// the conversation has no unanswered call.
	StopOnLoopBreak bool
	// OnEvent, if set, is called from the tools' goroutines when calls run
	// concurrently (Concurrency or ConcurrentLimit above 1), so it must be
	// safe for concurrent use.
	OnEvent func(Event)
}

// maxConsecutiveRecoveries bounds consecutive RecoverModelError retries so a
// faulty recovery hook cannot loop indefinitely when CountTurn is false.
const maxConsecutiveRecoveries = 8

func stopError(err error) (*StopError, bool) {
	var se *StopError
	if errors.As(err, &se) && se != nil {
		return se, true
	}
	return nil, false
}

// Run continues the conversation in messages until the model answers
// without calling a tool. On ErrMaxTurns, ErrDeferred, a model error or a
// canceled context, the Result holds the conversation so far.
func (l *Loop) Run(ctx context.Context, messages []Message) (Result, error) {
	res := Result{Messages: append([]Message(nil), messages...)}
	// One pause scope for the run and the tasks it starts (PauseRun).
	ctx = WithPause(ctx)
	// Streamed text goes to OnEvent and WithStream funcs, not WithEvents
	// funcs: the model streams only when someone wants it.
	streaming := l.OnEvent != nil
	if obs := observers(ctx); len(obs) > 0 {
		copied, own := *l, l.OnEvent
		copied.OnEvent = func(e Event) {
			if own != nil {
				own(e)
			}
			streamEvt := e.Kind == TextDelta || e.Kind == ReasoningDelta || e.Kind == ReasoningDone || e.Kind == ToolCallDelta || e.Kind == ToolCallDone
			for _, o := range obs {
				if o.text || !streamEvt {
					o.fn(e)
				}
			}
		}
		l = &copied
		for _, o := range obs {
			streaming = streaming || o.text
		}
	}
	maxTurns := l.MaxTurns
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	var (
		forceNoTools          bool
		extraTurnUsed         bool
		loopBreakExtraUsed    bool
		lastTurnNudged        bool
		toolLimitNudged       bool
		consecutiveRecoveries int
		detector              = LoopDetector{MaxConsecutive: l.MaxConsecutiveToolCalls}
	)
	for res.Turns < maxTurns {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if _, ok := Paused(ctx); ok {
			// The host paused the run: stop before the next model call, with
			// every call answered.
			res.StopReason = StopPaused
			return res, nil
		}
		res.Turns++
		hasTools := len(l.Tools) > 0 || l.ToolsForTurn != nil
		spent := l.MaxToolCalls > 0 && res.ToolCalls >= l.MaxToolCalls
		last := l.AnswerOnLastTurn && res.Turns == maxTurns
		if spent && !toolLimitNudged && l.ToolLimitMessage != "" && hasTools {
			toolLimitNudged = true
			res.Messages = append(res.Messages, Message{Role: User, Content: l.ToolLimitMessage, Source: SourceLoop})
		} else if last && !spent && !forceNoTools && !lastTurnNudged && l.LastTurnMessage != "" && hasTools && res.Turns > 1 && res.ToolCalls > 0 {
			lastTurnNudged = true
			res.Messages = append(res.Messages, Message{Role: User, Content: l.LastTurnMessage, Source: SourceLoop})
		}
		if l.BeforeTurn != nil {
			msgs, err := l.BeforeTurn(ctx, res.Turns, res.Messages)
			if err != nil {
				if se, ok := stopError(err); ok {
					if msgs != nil {
						res.Messages = msgs
					}
					res.StopReason = se.Reason
					return res, nil
				}
				return res, err
			}
			res.Messages = msgs
		}
		turnTools := l.Tools
		if l.ToolsForTurn != nil {
			var err error
			turnTools, err = l.ToolsForTurn(ctx, res.Turns, res.Messages)
			if err != nil {
				if se, ok := stopError(err); ok {
					res.StopReason = se.Reason
					return res, nil
				}
				return res, err
			}
		}
		if _, ok := Paused(ctx); ok {
			// A pre-model hook paused the run: stop before the model call.
			res.StopReason = StopPaused
			return res, nil
		}
		req := Request{
			System:         l.System,
			Messages:       res.Messages,
			Tools:          turnTools,
			Output:         l.Output,
			PromptCacheKey: l.PromptCacheKey,
		}
		turnForcedNoTools := forceNoTools
		forceNoTools = false
		req.NoToolCalls = turnForcedNoTools || (len(turnTools) > 0 && (spent || last))
		if req.NoToolCalls && l.OmitToolsWhenNoToolCalls {
			req.Tools = nil
		}
		// held is the turn's text while Check may still reject it. The
		// mutex keeps a Model that breaks OnText's contract from racing.
		var (
			mu             sync.Mutex
			held           []Event
			closed         bool
			streamedOutput bool
		)
		if streaming {
			turn := res.Turns
			// Emitting under mu keeps an event from reaching OnEvent after
			// the turn closed, and so after Run returned.
			req.OnText = func(text string) {
				e := Event{Kind: TextDelta, Turn: turn, Text: text}
				mu.Lock()
				defer mu.Unlock()
				switch {
				case closed:
				case l.Check != nil:
					held = append(held, e)
				default:
					streamedOutput = true
					l.emit(e)
				}
			}
			// Reasoning isn't the answer: Check doesn't hold it back.
			req.OnReasoning = func(text string) {
				mu.Lock()
				defer mu.Unlock()
				if !closed {
					streamedOutput = true
					l.emit(Event{Kind: ReasoningDelta, Turn: turn, Text: text})
				}
			}
			req.OnReasoningDone = func() {
				mu.Lock()
				defer mu.Unlock()
				if !closed {
					streamedOutput = true
					l.emit(Event{Kind: ReasoningDone, Turn: turn})
				}
			}
			req.OnToolCallDelta = func(id, name, argsDelta string) {
				mu.Lock()
				defer mu.Unlock()
				if !closed {
					streamedOutput = true
					call := &ToolCall{ID: id, Name: name}
					l.emit(Event{Kind: ToolCallDelta, Turn: turn, Call: call, Text: argsDelta})
				}
			}
			req.OnToolCallDone = func(id, name string) {
				mu.Lock()
				defer mu.Unlock()
				if !closed {
					streamedOutput = true
					call := &ToolCall{ID: id, Name: name}
					l.emit(Event{Kind: ToolCallDone, Turn: turn, Call: call})
				}
			}
		}
		resp, err := l.Model.Complete(ctx, req)
		mu.Lock()
		closed = true
		exposed := streamedOutput
		mu.Unlock()
		if err != nil {
			res.Usage.add(resp.Usage)
			if l.RecoverModelError != nil && ctx.Err() == nil && !exposed {
				rec, recErr := l.RecoverModelError(ctx, res.Turns, req, resp, err)
				if recErr != nil {
					if se, ok := stopError(recErr); ok {
						res.StopReason = se.Reason
						return res, nil
					}
					return res, fmt.Errorf("afagent: turn %d: %w", res.Turns, errors.Join(err, recErr))
				}
				if rec.Retry && consecutiveRecoveries < maxConsecutiveRecoveries && (!rec.CountTurn || res.Turns < maxTurns) {
					consecutiveRecoveries++
					if rec.Messages != nil {
						res.Messages = rec.Messages
					}
					if turnForcedNoTools || rec.ForceNoTools {
						forceNoTools = true
					}
					if !rec.CountTurn {
						res.Turns--
					}
					continue
				}
			}
			if (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && resp.Message.Content != "" && len(resp.Message.ToolCalls) == 0 {
				resp.Message.Role = Assistant
				res.Messages = append(res.Messages, resp.Message)
				res.Final = resp.Message.Content
			}
			return res, fmt.Errorf("afagent: turn %d: %w", res.Turns, err)
		}
		consecutiveRecoveries = 0
		resp.Message.Role = Assistant
		res.Usage.add(resp.Usage)
		res.Messages = append(res.Messages, resp.Message)
		final := len(resp.Message.ToolCalls) == 0
		var rejected error
		if final && l.Check != nil {
			rejected = l.Check(resp.Message.Content)
			var nilFB *AnswerFeedback
			if errors.As(rejected, &nilFB) && nilFB == nil {
				rejected = errors.New("afagent: answer rejected")
			}
		}
		if rejected == nil {
			for _, e := range held {
				l.emit(e)
			}
		}
		l.emit(Event{Kind: ModelResponded, Turn: res.Turns, Response: &resp})
		if final {
			detector.Reset()
			if rejected != nil {
				l.emit(Event{Kind: AnswerRejected, Turn: res.Turns, Err: rejected})
				var fb *AnswerFeedback
				isFB := errors.As(rejected, &fb)
				if isFB && fb.ExtraTurn && res.Turns == maxTurns && !extraTurnUsed {
					maxTurns++
					extraTurnUsed = true
				}
				if res.Turns == maxTurns {
					// No turn is left to ask again: end on the rejected answer.
					return res, fmt.Errorf("%w: the last answer was rejected: %w", ErrMaxTurns, rejected)
				}
				if isFB {
					message := fb.Message
					if message == "" {
						message = fmt.Sprintf("Your answer was rejected: %v. Answer again.", rejected)
					}
					res.Messages = append(res.Messages, Message{Role: User, Content: message, Source: SourceLoop})
					if fb.NoToolCalls {
						forceNoTools = true
					}
				} else {
					res.Messages = append(res.Messages, Message{Role: User, Content: fmt.Sprintf("Your answer was rejected: %v. Answer again.", rejected), Source: SourceLoop})
				}
				continue
			}
			res.Final = resp.Message.Content
			// Both limits may hold on the last turn; each reports itself.
			res.OutOfToolCalls = req.NoToolCalls && spent
			res.OutOfTurns = req.NoToolCalls && last
			return res, nil
		}
		if l.MaxConsecutiveToolCalls > 0 && !turnForcedNoTools {
			if det, broken := detector.RecordTurn(res.Turns, resp.Message.ToolCalls); broken {
				res.LoopBroken = true
				l.emit(Event{Kind: LoopBroken, Turn: res.Turns, Call: &det.Call})
				for _, call := range resp.Message.ToolCalls {
					res.Messages = append(res.Messages, Message{
						Role:       Tool,
						ToolCallID: call.ID,
						Content:    l.loopBreakResultText(),
						IsError:    true,
					})
				}
				detector.Reset()
				if l.StopOnLoopBreak {
					return res, fmt.Errorf("%w: %s with the same arguments %d turns in a row", ErrLoopBroken, det.Call.Name, det.ConsecutiveCalls)
				}
				if res.Turns == maxTurns {
					if loopBreakExtraUsed {
						return res, ErrMaxTurns
					}
					maxTurns++
					loopBreakExtraUsed = true
				}
				res.Messages = append(res.Messages, Message{
					Role:    User,
					Content: l.loopBreakMessageText(),
					Source:  SourceLoop,
				})
				forceNoTools = true
				continue
			}
		}
		if req.NoToolCalls && spent {
			return res, fmt.Errorf("%w: the model called tools after running %d", ErrMaxToolCalls, res.ToolCalls)
		}
		if req.NoToolCalls && last {
			// The model called tools it was told it couldn't; running them
			// would leave their results unanswered.
			return res, fmt.Errorf("%w: the model called tools on its last turn, when it was to answer", ErrMaxTurns)
		}
		if req.NoToolCalls {
			return res, errors.New("afagent: the model called tools when it was told not to")
		}
		if l.BeforeTools != nil {
			if err := l.BeforeTools(ctx, res.Turns, resp, res.Usage); err != nil {
				if se, ok := stopError(err); ok {
					res.StopReason = se.Reason
					res.Deferred = append([]ToolCall(nil), resp.Message.ToolCalls...)
					return res, nil
				}
				return res, err
			}
		}
		calls := resp.Message.ToolCalls
		var validationErrs []error
		if l.ValidateToolCall != nil {
			validationErrs = make([]error, len(calls))
			for i, call := range calls {
				validationErrs[i] = l.ValidateToolCall(ctx, call)
			}
		}
		limitRefused := make([]bool, len(calls))
		limitHit := false
		if l.MaxToolCalls > 0 {
			remaining := max(0, l.MaxToolCalls-res.ToolCalls)
			for i, call := range calls {
				if validationErrs != nil && validationErrs[i] != nil {
					continue
				}
				if l.CountToolCall != nil && !l.CountToolCall(call) {
					continue
				}
				if remaining > 0 {
					remaining--
				} else {
					limitRefused[i] = true
					limitHit = true
				}
			}
		}
		b := l.runTools(ctx, res.Turns, calls, validationErrs, limitRefused)
		res.Messages = append(res.Messages, b.results...)
		res.ToolCalls += b.counted
		if len(b.deferred) > 0 {
			res.Deferred = b.deferred
		}
		if len(b.interrupted) > 0 {
			res.Interrupted = b.interrupted
		}
		if b.err != nil {
			return res, b.err
		}
		if len(b.deferred) > 0 {
			if b.paused {
				// A task also waits for its host: say so, as below.
				res.StopReason = StopAwaitingApproval
			}
			return res, ErrDeferred
		}
		if l.AfterTools != nil {
			msgs, err := l.AfterTools(ctx, res.Turns, res.Messages)
			if err != nil {
				if se, ok := stopError(err); ok {
					if msgs != nil {
						res.Messages = msgs
					}
					res.StopReason = se.Reason
					return res, nil
				}
				return res, err
			}
			res.Messages = msgs
		}
		if b.paused {
			// A task waits for its host, such as for an approval: every
			// call is answered, and the run ends after the batch.
			res.StopReason = StopAwaitingApproval
			return res, nil
		}
		if limitHit && res.Turns < maxTurns && len(turnTools) > 0 && l.ToolLimitMessage != "" && !toolLimitNudged {
			toolLimitNudged = true
			res.Messages = append(res.Messages, Message{Role: User, Content: l.ToolLimitMessage, Source: SourceLoop})
		}
	}
	return res, ErrMaxTurns
}

func (l *Loop) emit(e Event) {
	if l.OnEvent != nil {
		l.OnEvent(e)
	}
}

func (l *Loop) limitResultText() string {
	if l.ToolLimitResult != "" {
		return l.ToolLimitResult
	}
	return fmt.Sprintf("not run: the limit of %d tool calls is reached; answer with what you have", l.MaxToolCalls)
}

func (l *Loop) loopBreakResultText() string {
	if l.LoopBreakResult != "" {
		return l.LoopBreakResult
	}
	return "not run: repeated identical tool call loop detected; synthesize your answer from the results you already have"
}

func (l *Loop) loopBreakMessageText() string {
	if l.LoopBreakMessage != "" {
		return l.LoopBreakMessage
	}
	return "You have called the same tool with identical arguments multiple times in a row. Stop calling tools and write your final answer now using the information you already gathered."
}

func (l *Loop) formatToolErr(err error) string {
	if l.FormatToolError != nil {
		return l.FormatToolError(err)
	}
	return err.Error()
}

// outcome is what one dispatched call came to.
type outcome struct {
	msg         Message
	err         error
	interrupted bool
	deferred    bool
	// paused is a subagent task answered as waiting for its host.
	paused bool
}

// isInterrupt reports whether err ends the run: a resumable subagent
// task's interruption, or what InterruptTool matches. A task's answered
// result (*TaskError) never does.
func (l *Loop) isInterrupt(err error) bool {
	if err == nil {
		return false
	}
	var te *TaskError
	if errors.As(err, &te) {
		return false
	}
	var ti *TaskInterrupt
	if errors.As(err, &ti) {
		return l.ResumableTasks
	}
	return l.InterruptTool != nil && l.InterruptTool(err)
}

// runCall dispatches one call and classifies its outcome.
func (l *Loop) runCall(ctx context.Context, turn int, call ToolCall) outcome {
	l.emit(Event{Kind: ToolCalled, Turn: turn, Call: &call})
	out, err := l.dispatch(ctx, call)
	o := outcome{msg: Message{Role: Tool, ToolCallID: call.ID, Content: out}, err: err}
	o.interrupted = l.isInterrupt(err)
	var te *TaskError
	var ti *TaskInterrupt
	switch {
	case o.interrupted || err == nil:
	case errors.As(err, &te):
		o.paused = te.Envelope.Status == TaskNeedsApproval
	case errors.As(err, &ti):
		// A task's interruption that isn't resumable here is answered as
		// waiting, so no call is left unanswered.
		err = &TaskError{Envelope: ti.envelope(TaskNeedsApproval, ti.Reason), Interrupt: ti}
		o.err, o.paused = err, true
	}
	// A task's answered result (*TaskError) is never deferred: the model
	// reads it, as it does its siblings' results.
	answered := errors.As(err, &te)
	o.deferred = !o.interrupted && !answered && err != nil && l.DeferTool != nil && l.DeferTool(err)
	if err != nil && !o.deferred {
		o.msg.Content, o.msg.IsError = l.formatToolErr(err), true
	}
	if o.deferred {
		l.emit(Event{Kind: ToolReturned, Turn: turn, Call: &call, Deferred: true, Err: err})
	} else {
		l.emit(Event{Kind: ToolReturned, Turn: turn, Call: &call, Result: o.msg.Content, Err: err})
	}
	return o
}

// batch is what a turn's tool calls came to.
type batch struct {
	// results are the tool messages, in call order.
	results     []Message
	counted     int
	deferred    []ToolCall
	interrupted []ToolCall
	// paused is a task answered as waiting for its host.
	paused bool
	// err is the interruption that ended the batch.
	err error
}

// runTools runs the calls of one turn and returns their results in call
// order, since providers expect them so, with the calls deferred and
// interrupted, and the interruption that ended the batch.
func (l *Loop) runTools(ctx context.Context, turn int, calls []ToolCall, validationErrs []error, limitRefused []bool) (b batch) {
	refused := func(i int) bool { return (validationErrs != nil && validationErrs[i] != nil) || limitRefused[i] }
	refusal := func(i int) Message {
		call := calls[i]
		if validationErrs != nil && validationErrs[i] != nil {
			content := l.formatToolErr(validationErrs[i])
			l.emit(Event{Kind: ToolReturned, Turn: turn, Call: &call, Result: content, Err: validationErrs[i]})
			return Message{Role: Tool, ToolCallID: call.ID, Content: content, IsError: true}
		}
		return Message{Role: Tool, ToolCallID: call.ID, Content: l.limitResultText(), IsError: true}
	}
	counts := func(call ToolCall) bool { return l.CountToolCall == nil || l.CountToolCall(call) }
	var (
		dispatched []ToolCall
		index      = make([]int, len(calls))
		together   = make([]bool, len(calls))
	)
	for i, call := range calls {
		if refused(i) {
			continue
		}
		index[i] = len(dispatched)
		dispatched = append(dispatched, call)
		together[i] = l.ConcurrentCall != nil && l.ConcurrentCall(call)
	}
	plan := &batchPlan{}
	callCtx := func(i int) context.Context {
		return context.WithValue(ctx, callKey{}, CallInfo{Turn: turn, Index: index[i], Batch: dispatched, ResumableTasks: l.ResumableTasks, plan: plan})
	}
	var interrupts []error
	collect := func(call ToolCall, o outcome) {
		b.paused = b.paused || o.paused
		switch {
		case o.interrupted:
			b.interrupted = append(b.interrupted, call)
			interrupts = append(interrupts, o.err)
		case o.deferred:
			b.deferred = append(b.deferred, call)
		default:
			b.results = append(b.results, o.msg)
		}
	}
	done := func() batch {
		switch len(interrupts) {
		case 0:
		case 1:
			b.err = interrupts[0]
		default:
			b.err = errors.Join(interrupts...)
		}
		return b
	}
	// runGroup runs calls[from:to] at once and returns their outcomes in
	// call order. ConcurrentCall calls run at most taskLimit at a time and
	// the others at most otherLimit, so tasks don't take other calls' slots.
	runGroup := func(from, to, otherLimit, taskLimit int) []outcome {
		outs := make([]outcome, to-from)
		other := make(chan struct{}, max(1, otherLimit))
		tasks := make(chan struct{}, max(1, taskLimit))
		var wg sync.WaitGroup
		for i := from; i < to; i++ {
			if refused(i) {
				continue
			}
			sem := other
			if together[i] {
				sem = tasks
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				outs[i-from] = l.runCall(callCtx(i), turn, calls[i])
			}(i)
		}
		wg.Wait()
		return outs
	}
	gated := l.InterruptTool != nil || l.DeferTool != nil
	// Tasks run up to ConcurrentLimit at once, or Concurrency without one.
	taskLimit := l.ConcurrentLimit
	if taskLimit <= 0 {
		taskLimit = l.Concurrency
	}

	if !gated && l.Concurrency > 1 && len(calls) > 1 {
		// Every call at once. Refusals are reported first, in order, as
		// before the calls start.
		refusals := map[int]Message{}
		for i := range calls {
			if refused(i) {
				refusals[i] = refusal(i)
			} else if counts(calls[i]) {
				b.counted++
			}
		}
		outs := runGroup(0, len(calls), l.Concurrency, taskLimit)
		for i, call := range calls {
			if m, ok := refusals[i]; ok {
				b.results = append(b.results, m)
				continue
			}
			collect(call, outs[i])
		}
		return done()
	}

	for i := 0; i < len(calls); {
		if taskLimit > 1 && together[i] {
			j := i + 1
			for j < len(calls) && together[j] {
				j++
			}
			if j-i > 1 {
				if gated && ctx.Err() != nil {
					b.err = ctx.Err()
					return b
				}
				outs := runGroup(i, j, 1, taskLimit)
				for k := i; k < j; k++ {
					if counts(calls[k]) {
						b.counted++
					}
					collect(calls[k], outs[k-i])
				}
				if len(interrupts) > 0 {
					return done()
				}
				i = j
				continue
			}
		}
		if refused(i) {
			b.results = append(b.results, refusal(i))
			i++
			continue
		}
		if gated && ctx.Err() != nil {
			b.err = ctx.Err()
			return b
		}
		o := l.runCall(callCtx(i), turn, calls[i])
		if counts(calls[i]) {
			b.counted++
		}
		collect(calls[i], o)
		if o.interrupted {
			return done()
		}
		i++
	}
	return done()
}

func (l *Loop) dispatch(ctx context.Context, call ToolCall) (out string, err error) {
	if l.Dispatch == nil {
		return "", fmt.Errorf("no tools are available")
	}
	defer func() {
		// A panicking tool fails its call, not the server.
		if p := recover(); p != nil {
			out, err = "", fmt.Errorf("tool %s failed: %v", call.Name, p)
		}
	}()
	return l.Dispatch(ctx, call)
}

// ClientEvent is what of e is safe to show the end user, as a server-sent
// event: its name and data. Tool arguments, results and errors stay on the
// server; ok is false for events with nothing to show.
//
//	text            {"text": "..."}          the answer as it is written
//	reasoning       {"text": "..."}          the model's reasoning summary
//	tool_called     {"name": "lookup_order"}
//	tool_returned   {"name": "lookup_order", "failed": false}
//	answer_rejected {}                       the model is asked again
func ClientEvent(e Event) (name string, data any, ok bool) {
	switch e.Kind {
	case TextDelta:
		return "text", map[string]string{"text": e.Text}, true
	case ReasoningDelta:
		return "reasoning", map[string]string{"text": e.Text}, true
	case ToolCalled:
		if e.Call == nil {
			return "", nil, false
		}
		return "tool_called", map[string]string{"name": e.Call.Name}, true
	case ToolReturned:
		if e.Call == nil {
			return "", nil, false
		}
		if e.Deferred {
			return "tool_returned", map[string]any{"name": e.Call.Name, "failed": false, "deferred": true}, true
		}
		return "tool_returned", map[string]any{"name": e.Call.Name, "failed": e.Err != nil}, true
	case AnswerRejected:
		return "answer_rejected", struct{}{}, true
	}
	return "", nil, false
}

// Batch is a turn's tool calls, for a host that runs its own model loop
// and its own batches: RunBatch runs them as Loop runs a turn's calls,
// with subagent tasks numbered in call order, capped by MaxTasks, and
// sharing the workspace of ctx (WithWorkspace).
type Batch struct {
	// Turn is the host's turn number. Tasks are numbered per batch, in
	// call order; each RunBatch call is a batch of its own.
	Turn  int
	Calls []ToolCall
	// Dispatch runs one call. For a subagent task it calls DispatchTask.
	Dispatch func(ctx context.Context, call ToolCall) (string, error)
	// TaskCall reports the calls that run subagent tasks.
	TaskCall func(ToolCall) bool
	// MaxTasks and Concurrency are as on a generated agent: tasks run up
	// to MaxTasks at once (Concurrency when 0), other calls up to
	// Concurrency.
	MaxTasks    int
	Concurrency int
	// InterruptTool, DeferTool, ResumableTasks, FormatToolError,
	// CountToolCall and OnEvent are as on Loop.
	InterruptTool   func(error) bool
	DeferTool       func(error) bool
	ResumableTasks  bool
	FormatToolError func(error) string
	CountToolCall   func(ToolCall) bool
	OnEvent         func(Event)
}

// BatchResult is what a Batch came to.
type BatchResult struct {
	// Results are the tool messages, in call order. Interrupted and
	// deferred calls, and calls after an interruption, have none.
	Results     []Message
	ToolCalls   int
	Deferred    []ToolCall
	Interrupted []ToolCall
	// Paused means a task waits for its host (TaskNeedsApproval): end the
	// turn, as Loop does with StopAwaitingApproval.
	Paused bool
	// Err is the interruption that ended the batch, or ErrDeferred.
	Err error
}

// RunBatch runs a host's tool batch the way Loop runs a turn's calls.
func RunBatch(ctx context.Context, b Batch) BatchResult {
	l := &Loop{
		Dispatch: b.Dispatch, ConcurrentCall: b.TaskCall, ConcurrentLimit: b.MaxTasks, Concurrency: b.Concurrency,
		InterruptTool: b.InterruptTool, DeferTool: b.DeferTool, ResumableTasks: b.ResumableTasks,
		FormatToolError: b.FormatToolError, CountToolCall: b.CountToolCall, OnEvent: b.OnEvent,
	}
	if l.ConcurrentCall == nil {
		l.ConcurrentCall = func(ToolCall) bool { return false }
	}
	// A cap of 1 runs tasks in order; ConcurrentLimit needs above 1.
	r := l.runTools(WithPause(ctx), b.Turn, b.Calls, nil, make([]bool, len(b.Calls)))
	out := BatchResult{Results: r.results, ToolCalls: r.counted, Deferred: r.deferred, Interrupted: r.interrupted, Paused: r.paused, Err: r.err}
	if out.Err == nil && len(out.Deferred) > 0 {
		out.Err = ErrDeferred
	}
	return out
}
