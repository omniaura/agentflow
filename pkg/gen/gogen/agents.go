package gogen

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/decl"
	"github.com/omniaura/agentflow/pkg/token/coarse"
	"github.com/peyton-spencer/caseconv/bytcase"
)

// AfagentImport is the runtime package generated agent code imports.
const AfagentImport = "github.com/omniaura/agentflow/runtime/afagent"

// AfcompactImport is the runtime package generated agents import when they
// declare .compact, .budget, .proactive, or .recover.
const AfcompactImport = "github.com/omniaura/agentflow/runtime/afcompact"

// AfmodelImport is the runtime package generated agents import when they
// declare .watchdog or .recover.
const AfmodelImport = "github.com/omniaura/agentflow/runtime/afmodel"

// AfvfsImport is the runtime package generated agents import when they
// declare .workspace or call read_file or list_files.
const AfvfsImport = "github.com/omniaura/agentflow/runtime/afvfs"

// AfcomputerImport is the runtime package generated agents import when they
// declare .computer or call a coding built-in.
const AfcomputerImport = "github.com/omniaura/agentflow/runtime/afcomputer"

// codingCall is the afcomputer call that runs coding built-in name with
// its decoded args.
var codingCall = map[string]string{
	"read":  "afcomputer.ReadTool(ctx, args.Path, args.Offset, args.Limit)",
	"write": "afcomputer.WriteTool(ctx, args.Path, args.Content)",
	"edit":  "afcomputer.EditTool(ctx, args.Path, args.OldString, args.NewString, args.ReplaceAll)",
	"bash":  "afcomputer.BashTool(ctx, args.Command, args.TimeoutSeconds)",
	"ls":    "afcomputer.LsTool(ctx, args.Path)",
	"grep":  "afcomputer.GrepTool(ctx, args.Pattern, args.Path, args.Glob, args.IgnoreCase)",
	"glob":  "afcomputer.GlobTool(ctx, args.Pattern, args.Path)",
}

// isCoding reports whether r is a coding built-in.
func (r toolRef) isCoding() bool {
	return r.sub == nil && r.tool.Builtin && slices.Contains(decl.CodingBuiltins, r.tool.Name)
}

// promptName returns the Go type of prompt p in f, as GenFile names it.
func promptName(f ast.File, p ast.Prompt) string {
	if p.Title.Kind == coarse.Unset {
		return string(bytcase.ToCamel([]byte(f.Name)))
	}
	return string(bytcase.ToCamel(p.Title.Get(f.Content)))
}

// genAgents writes, per .agent section, a <Name>Tools interface with a
// method per tool, a <Name>Agent struct whose Run drives the
// afagent.Loop, and the dispatcher that decodes each call's arguments
// with the tool's strict decoder before calling the method.
func genAgents(buf *bytes.Buffer, f ast.File, siblings []ast.SiblingTool, siblingPatterns []ast.SiblingPattern, imports map[string]bool) error {
	for _, a := range f.Agents {
		system, err := agentSystem(f, a)
		if err != nil {
			return &DeclError{Offset: a.Start, Err: err}
		}
		tools, err := agentTools(f, a, siblings)
		if err != nil {
			return &DeclError{Offset: a.Start, Err: err}
		}
		returns, err := agentReturns(f, a)
		if err != nil {
			return &DeclError{Offset: a.Start, Err: err}
		}
		var patterns []*decl.Pattern
		for _, pname := range a.Patterns {
			pat, perr := ast.FindPattern(f.Patterns, siblingPatterns, pname)
			if perr != nil {
				return &DeclError{Offset: a.Start, Err: fmt.Errorf("agent %s: %w", a.Name, perr)}
			}
			patterns = append(patterns, pat)
		}
		imports["context"] = true
		imports[AfagentImport] = true
		if len(patterns) > 0 {
			imports[AfpatternImport] = true
			imports["strings"] = true
		}
		name := camel(a.Name)

		var methods, subs []toolRef
		messaging, builtinBash := false, false
		for i, r := range tools {
			switch {
			case r.isCoding():
				if !a.Computer {
					return &DeclError{Offset: a.Start, Err: fmt.Errorf("agent %s: %s runs on the agent's computer: add .computer", a.Name, r.tool.Name)}
				}
				imports[AftoolImport] = true
				builtinBash = builtinBash || r.tool.Name == "bash"
			case r.sub != nil:
				if a.Workspace {
					// With a workspace, the model may also give a task
					// inputs and a label.
					tools[i].inputs = lowerFirst(name) + "Task" + camel(r.sub.Name)
					r = tools[i]
				}
				subs = append(subs, r)
			case r.tool.Builtin && slices.Contains(decl.WorkspaceBuiltins, r.tool.Name):
				imports[AftoolImport] = true
				imports[AfvfsImport] = true
			case r.tool.Builtin:
				messaging = true
				imports[AftoolImport] = true
			default:
				methods = append(methods, r)
			}
		}
		if a.Workspace {
			imports[AfvfsImport] = true
		}
		if a.Computer {
			imports[AfcomputerImport] = true
			imports["errors"] = true
			if a.ComputerVirtual {
				imports[AfvfsImport] = true
			}
		}
		if len(methods) > 0 {
			fmt.Fprintf(buf, "// %sTools runs the tools of the %s agent. Each method gets the call's\n// decoded arguments; its result or error goes back to the model.\n", name, a.Name)
			fmt.Fprintf(buf, "type %sTools interface {\n", name)
			for _, r := range methods {
				t := r.tool
				tn := camel(t.Name)
				if desc := firstLine(t.Description); desc != "" {
					fmt.Fprintf(buf, "// %s: %s\n", tn, desc)
				}
				fmt.Fprintf(buf, "%s(ctx context.Context, args %sArgs) (string, error)\n", tn, tn)
			}
			buf.WriteString("}\n\n")
		}

		hasWatchdog := a.WatchdogFirstChunk > 0 || a.WatchdogStall > 0
		hasContext := a.Compact || a.Budget || a.Proactive || a.Recover
		if hasWatchdog {
			imports["time"] = true
			imports[AfmodelImport] = true
		}
		if hasContext {
			imports[AfcompactImport] = true
			if a.Recover {
				imports[AfmodelImport] = true
			}
		}

		fmt.Fprintf(buf, "// %sAgent is the %s agent.", name, a.Name)
		if a.Description != "" {
			buf.WriteString("\n//\n")
			for _, l := range strings.Split(a.Description, "\n") {
				fmt.Fprintf(buf, "// %s\n", strings.TrimRight(l, " \t"))
			}
		} else {
			buf.WriteString("\n")
		}
		fmt.Fprintf(buf, "type %sAgent struct {\n", name)
		buf.WriteString("Model afagent.Model\n")
		if a.SystemNone {
			buf.WriteString("// System is the runtime-assembled system prompt (.system none).\nSystem string\n")
		}
		if len(methods) > 0 {
			fmt.Fprintf(buf, "Tools %sTools\n", name)
		}
		if messaging {
			buf.WriteString("// Messenger runs the send_message and list_agents tools, such as an\n// afthread.Messenger for this agent's owner, with From set to this agent.\nMessenger afagent.Messenger\n")
		}
		for _, r := range subs {
			sn := camel(r.sub.Name)
			fmt.Fprintf(buf, "// %s runs the %s agent on a task the model writes, and returns its\n// answer. Set it to (&%sAgent{...}).AsTool(...) or AsToolWith(...), or to\n// any func.\n%s func(ctx context.Context, task string) (string, error)\n", sn, r.sub.Name, sn, sn)
		}
		if len(subs) > 0 {
			buf.WriteString("// MaxTasks is how many subagent tasks of a turn run at once, even when\n// InterruptTool keeps other calls sequential")
			if a.MaxTasks > 0 {
				fmt.Fprintf(buf, "; 0 or less means %d.\n", a.MaxTasks)
			} else {
				buf.WriteString("; 0 or less leaves them to\n// Concurrency.\n")
			}
			buf.WriteString("MaxTasks int\n")
			buf.WriteString("// ResumableTasks lets a subagent task that its InterruptTool or DeferTool\n// stopped, such as for an approval, end the run with an\n// *afagent.TaskInterrupt for the host to resume with ResumeTask. Without\n// it, the task is answered with a needs_approval envelope, the batch runs\n// on, and the run stops after it (StopReason afagent.StopAwaitingApproval)\n// with every call answered.\nResumableTasks bool\n")
		}
		if a.Workspace {
			buf.WriteString("// Workspace is the files the run's tools and subagent tasks share; each\n// task gets a folder, /tasks/<n>/. Nil means the workspace of a task this\n// run is for, or else a new in-memory one, discarded with the run.\nWorkspace afvfs.FS\n")
		}
		if a.Computer {
			buf.WriteString("// Computer is the machine the agent's coding tools run on, such as\n// afcomputer.Local or a host's sandbox; bash is offered only when it is an\n// afcomputer.Shell. Nil means the computer of the run this agent is a task\n// of (afcomputer.FromContext)")
			if a.ComputerVirtual {
				buf.WriteString(" when that is\n// virtual too, or else a new in-memory one (afcomputer.Virtual),\n// discarded with the run. A caller's real computer is never used.\n")
			} else {
				buf.WriteString("; without one, Run fails.\n")
			}
			buf.WriteString("Computer afcomputer.Computer\n")
		}
		if len(patterns) > 0 {
			buf.WriteString("// PromptParser overrides the agent's compiled .patterns parser when non-nil.\nPromptParser *afpattern.Parser\n")
			buf.WriteString("// OnPromptMatches transforms messages using pre-turn pattern tool results.\n// When nil, matched tool calls and their results are appended before turn 0.\nOnPromptMatches func(ctx context.Context, messages []afagent.Message, results []afpattern.CallResult) ([]afagent.Message, error)\n")
		}
		buf.WriteString("// SelectTools, when set, picks the tools of each run as another agent's\n// task (AsTool) from AdditionalTools, such as the ones most relevant to\n// the task. Calls to tools it left out are refused.\nSelectTools func(ctx context.Context, task string, available []afagent.ToolSpec) ([]afagent.ToolSpec, error)\n")
		buf.WriteString("// HideSelectedTools keeps a task's selected tools out of the model's tool\n// list: they reach only the prompt builder (AsToolWith) and\n// afagent.TaskFromContext, for a code tool to call.\nHideSelectedTools bool\n")
		buf.WriteString("// MaxTurns bounds the model calls of a run")
		if a.MaxTurns > 0 {
			fmt.Fprintf(buf, "; 0 or less means %d.\n", a.MaxTurns)
		} else {
			buf.WriteString("; 0 or less means afagent.DefaultMaxTurns.\n")
		}
		buf.WriteString("MaxTurns int\n")
		buf.WriteString("// MaxToolCalls bounds the tool calls of a run; once they have run, the\n// model answers without tools")
		if a.MaxToolCalls > 0 {
			fmt.Fprintf(buf, ". 0 or less means %d.\n", a.MaxToolCalls)
		} else {
			buf.WriteString(". 0 or less means no bound.\n")
		}
		buf.WriteString("MaxToolCalls int\n")
		buf.WriteString("// Concurrency is how many tool calls of a turn run at once.\nConcurrency int\n")
		buf.WriteString("// InterruptTool ends a run on selected tool errors. Calls are sequential\n// in this mode; the host must resolve outstanding calls before resuming.\nInterruptTool func(error) bool\n")
		buf.WriteString("// DeferTool leaves matching tool calls unanswered for later resolution\n// while processing sibling calls, returning Result.Deferred and ErrDeferred.\nDeferTool func(error) bool\n")
		buf.WriteString("// CountToolCall reports whether a call counts against MaxToolCalls.\nCountToolCall func(afagent.ToolCall) bool\n")
		buf.WriteString("// FormatToolError formats recoverable tool errors into tool messages.\nFormatToolError func(error) string\n")
		buf.WriteString("// ValidateToolCall checks each call before dispatch and MaxToolCalls.\nValidateToolCall func(ctx context.Context, call afagent.ToolCall) error\n")
		if a.LoopBreak > 0 {
			fmt.Fprintf(buf, "// MaxConsecutiveToolCalls breaks repeated identical single-tool loops; 0 or less means %d.\n// Run as a task in a caller's workspace, a loop ends the task as failed.\nMaxConsecutiveToolCalls int\n", a.LoopBreak)
		} else {
			buf.WriteString("// MaxConsecutiveToolCalls breaks repeated identical single-tool loops.\n// Run as a task in a caller's workspace, a loop ends the task as failed,\n// and 0 means afagent.DefaultTaskLoopBreak; a negative value turns it off.\nMaxConsecutiveToolCalls int\n")
		}
		buf.WriteString("// LoopBreakMessage and LoopBreakResult customize the prompt and synthetic\n// tool error emitted when MaxConsecutiveToolCalls breaks a loop.\nLoopBreakMessage string\nLoopBreakResult string\n")
		buf.WriteString("// ToolsForTurn optionally resolves the offered tools before each model call\n// (dispatch still enforces the prepared catalog).\nToolsForTurn func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.ToolSpec, error)\n")
		if a.OmitTools {
			buf.WriteString("// KeepToolsWhenNoToolCalls disables .omittools for a specific run.\nKeepToolsWhenNoToolCalls bool\n")
		} else {
			buf.WriteString("// OmitToolsWhenNoToolCalls clears Request.Tools on no-tool synthesis turns.\nOmitToolsWhenNoToolCalls bool\n")
		}
		buf.WriteString("// PromptCacheKey sets Request.PromptCacheKey on every model turn.\nPromptCacheKey string\n")
		buf.WriteString("// Allow selects the tools offered in a run. Nil allows every tool.\nAllow func(ctx context.Context, tool string) bool\n")
		buf.WriteString("// AdditionalTools and DispatchAdditional supply per-run host tools.\n// Names must be unique; DispatchAdditional must enforce the host's gate.\nAdditionalTools []afagent.ToolSpec\nDispatchAdditional func(context.Context, afagent.ToolCall) (string, error)\n")
		buf.WriteString("// OnEvent, when set, sees each model response and tool call. When calls\n// run at once (Concurrency or MaxTasks above 1) it is called concurrently.\nOnEvent func(afagent.Event)\n")
		buf.WriteString("// BeforeTurn, when set, may replace the conversation before each model\n// call: to compact a long one, or add messages that arrived meanwhile.\nBeforeTurn func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error)\n")
		buf.WriteString("// BeforeTools can stop a batch after a model response and before any\n// tool starts, using the response and accumulated usage.\nBeforeTools func(ctx context.Context, turn int, response afagent.Response, usage afagent.Usage) error\n")
		buf.WriteString("// AfterTools runs after a completed tool batch before the next turn.\nAfterTools func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error)\n")
		buf.WriteString("// RecoverModelError inspects a failed model call and may direct a retry.\nRecoverModelError func(ctx context.Context, turn int, req afagent.Request, resp afagent.Response, err error) (afagent.ModelRecovery, error)\n")
		buf.WriteString("// LastTurnMessage, ToolLimitMessage, and ToolLimitResult customize\n// loop-generated limit prompts and over-limit tool results.\nLastTurnMessage string\nToolLimitMessage string\nToolLimitResult string\n")
		if hasWatchdog {
			fmt.Fprintf(buf, "// FirstChunkTimeout bounds waiting for the first streamed chunk; 0 means %s, negative disables it.\nFirstChunkTimeout time.Duration\n", a.WatchdogFirstChunk)
			fmt.Fprintf(buf, "// StallTimeout bounds silence between streamed chunks; 0 means %s, negative disables it.\nStallTimeout time.Duration\n", a.WatchdogStall)
			buf.WriteString("// FirstOutputBudget, when set, computes the per-call first-chunk timeout.\nFirstOutputBudget func(ctx context.Context) time.Duration\n")
		}
		if hasContext {
			buf.WriteString("// Context configures context-window budgeting, compaction, proactive\n// folding, and overflow recovery declared on this agent.\nContext afcompact.ContextConfig\n")
			buf.WriteString("// threadBefore is wired by ForThread to run after the context controller.\nthreadBefore func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error)\n")
		}
		buf.WriteString("// taskRun marks a run as a task in another agent's workspace: a repeated\n// tool call ends it as failed.\ntaskRun bool\n")
		if returns != nil {
			fmt.Fprintf(buf, "// Check, when set, vets a decoded answer beyond its schema, such as\n// that it covers every input. Its error goes back to the model as\n// written, and the model answers again within MaxTurns.\nCheck func(ctx context.Context, out %sOutput) error\n", camel(returns.Name))
		} else {
			buf.WriteString("// Output and CheckOutput supply a run-specific output contract. The host\n// validates the answer in CheckOutput; a schema alone is only a request.\nOutput *afagent.OutputSpec\nCheckOutput func(answer string) error\n")
		}
		buf.WriteString("}\n\n")

		fmt.Fprintf(buf, "// %sAgentTools describes the tools of the %s agent to the model.\n", name, a.Name)
		fmt.Fprintf(buf, "var %sAgentTools = []afagent.ToolSpec{\n", name)
		for _, r := range tools {
			d := r.def()
			fmt.Fprintf(buf, "{Name: %s.Name, Description: %s.Description, Schema: %s.Schema},\n", d, d, d)
		}
		buf.WriteString("}\n\n")
		for _, r := range subs {
			if r.inputs != "" {
				fmt.Fprintf(buf, "// %s is the %s agent as a tool of the %s agent, whose\n// workspace lets a task read inputs.\nvar %s = aftool.TaskWithInputs(%sAgentTool)\n\n", r.inputs, r.sub.Name, a.Name, r.inputs, camel(r.sub.Name))
			}
		}

		params := "ctx context.Context, messages ...afagent.Message"
		systemExpr := `""`
		if a.SystemNone {
			systemExpr = "a.System"
		} else if system != "" {
			params = "ctx context.Context, system *" + system + ", messages ...afagent.Message"
			systemExpr = "system.String()"
		}
		result := "afagent.Result"
		if returns != nil {
			result = name + "AgentResult"
			out := camel(returns.Name)
			fmt.Fprintf(buf, "// %s is a finished run of the %s agent: its answer, decoded, and\n// the run.\n", result, a.Name)
			fmt.Fprintf(buf, "type %s struct {\nOutput %sOutput\nafagent.Result\n}\n\n", result, out)
			fmt.Fprintf(buf, "// Run continues the conversation in messages until the model answers\n// without calling a tool, with a valid %s output, which it decodes.\n", returns.Name)
		} else {
			fmt.Fprintf(buf, "// Run continues the conversation in messages until the model answers\n// without calling a tool, and returns the answer and the conversation.\n")
		}
		fmt.Fprintf(buf, "func (a *%sAgent) Run(%s) (%s, error) {\nreturn a.run(ctx, %s, messages)\n}\n\n", name, params, result, systemExpr)
		fmt.Fprintf(buf, "// run runs the agent with a rendered system prompt.\nfunc (a *%sAgent) run(ctx context.Context, system string, messages []afagent.Message) (%s, error) {\n", name, result)
		buf.WriteString("maxTurns := a.MaxTurns\n")
		if a.MaxTurns > 0 {
			fmt.Fprintf(buf, "if maxTurns <= 0 {\nmaxTurns = %d\n}\n", a.MaxTurns)
		}
		buf.WriteString("maxToolCalls := a.MaxToolCalls\n")
		if a.MaxToolCalls > 0 {
			fmt.Fprintf(buf, "if maxToolCalls <= 0 {\nmaxToolCalls = %d\n}\n", a.MaxToolCalls)
		}
		buf.WriteString("maxConsecutive := a.MaxConsecutiveToolCalls\n")
		if a.LoopBreak > 0 {
			fmt.Fprintf(buf, "if maxConsecutive <= 0 {\nmaxConsecutive = %d\n}\n", a.LoopBreak)
		}
		buf.WriteString("if a.taskRun && maxConsecutive == 0 {\nmaxConsecutive = afagent.DefaultTaskLoopBreak\n}\n")
		maxConsecutiveExpr := "maxConsecutive"
		if len(subs) > 0 {
			buf.WriteString("maxTasks := a.MaxTasks\n")
			if a.MaxTasks > 0 {
				fmt.Fprintf(buf, "if maxTasks <= 0 {\nmaxTasks = %d\n}\n", a.MaxTasks)
			}
		}
		omitToolsExpr := "a.OmitToolsWhenNoToolCalls"
		if a.OmitTools {
			omitToolsExpr = "!a.KeepToolsWhenNoToolCalls"
		}
		allowExpr := "a.Allow"
		if a.Computer {
			if a.ComputerVirtual {
				// Asked for isolation: share a caller's computer only when
				// it is virtual too, never a real machine.
				buf.WriteString("computer := a.Computer\nif c := afcomputer.FromContext(ctx); computer == nil && afcomputer.IsVirtual(c) {\ncomputer = c\n}\n")
			} else {
				buf.WriteString("computer := a.Computer\nif computer == nil {\ncomputer = afcomputer.FromContext(ctx)\n}\n")
			}
			if a.ComputerVirtual {
				limits := ""
				if a.ComputerBytes > 0 {
					limits += fmt.Sprintf("MaxTotalBytes: %d", a.ComputerBytes)
				}
				if a.ComputerFiles > 0 {
					if limits != "" {
						limits += ", "
					}
					limits += fmt.Sprintf("MaxFiles: %d", a.ComputerFiles)
				}
				fmt.Fprintf(buf, "if computer == nil {\ncomputer = afcomputer.Virtual(afvfs.Limits{%s})\n}\n", limits)
			} else {
				fmt.Fprintf(buf, "if computer == nil {\nreturn %s{}, errors.New(%q)\n}\n", result, "the "+a.Name+" agent needs a computer (.computer): set its Computer field, such as to afcomputer.Local(dir, afcomputer.LocalOptions{})")
			}
			buf.WriteString("ctx = afcomputer.WithComputer(ctx, computer)\n")
			if builtinBash {
				// bash runs only on a computer with a shell.
				allowExpr = "afcomputer.Allow(computer, a.Allow)"
			}
		}
		fmt.Fprintf(buf, "catalog, err := afagent.PrepareTools(ctx, %sAgentTools, a.AdditionalTools, %s)\n", name, allowExpr)
		if returns == nil {
			buf.WriteString("if err != nil { return afagent.Result{}, err }\n")
		} else {
			fmt.Fprintf(buf, "if err != nil { return %s{}, err }\n", result)
		}
		imports["errors"] = true
		fmt.Fprintf(buf, "if catalog.HasAdditional() && a.DispatchAdditional == nil { return %s{}, errors.New(\"additional tools need a dispatcher\") }\n", result)
		if a.Workspace {
			limits := ""
			if a.WorkspaceBytes > 0 {
				limits += fmt.Sprintf("MaxTotalBytes: %d", a.WorkspaceBytes)
			}
			if a.WorkspaceFiles > 0 {
				if limits != "" {
					limits += ", "
				}
				limits += fmt.Sprintf("MaxFiles: %d", a.WorkspaceFiles)
			}
			taskTools := ""
			for _, r := range subs {
				taskTools += ", " + r.def() + ".Name"
			}
			fmt.Fprintf(buf, "ws := a.Workspace\nif ws == nil {\nws = afvfs.FromContext(ctx)\n}\nif ws == nil {\nws = afvfs.NewMemory(afvfs.Limits{%s})\n}\n", limits)
			fmt.Fprintf(buf, "if ctx, err = afagent.WithWorkspace(ctx, ws, messages%s); err != nil {\nreturn %s{}, err\n}\n", taskTools, result)
		}
		modelExpr := "a.Model"
		if hasWatchdog {
			modelExpr = "model"
			buf.WriteString("model := a.Model\nif model != nil {\n")
			fmt.Fprintf(buf, "firstChunk := a.FirstChunkTimeout\nif firstChunk == 0 {\nfirstChunk = %s\n} else if firstChunk < 0 {\nfirstChunk = 0\n}\n", goDuration(a.WatchdogFirstChunk))
			fmt.Fprintf(buf, "stall := a.StallTimeout\nif stall == 0 {\nstall = %s\n} else if stall < 0 {\nstall = 0\n}\n", goDuration(a.WatchdogStall))
			buf.WriteString("if a.FirstChunkTimeout >= 0 && a.FirstOutputBudget != nil {\nmodel = afmodel.WatchdogFunc(model, a.FirstOutputBudget, stall)\n} else {\nmodel = afmodel.Watchdog(model, firstChunk, stall)\n}\n}\n")
		}
		declaredDispatch := "nil"
		if len(tools) > 0 {
			declaredDispatch = "a.dispatch"
		}
		if len(patterns) > 0 {
			imports["strings"] = true
			patRules := make([]string, len(patterns))
			for i, pat := range patterns {
				patRules[i] = camel(pat.Name) + "Pattern"
			}
			fmt.Fprintf(buf, "promptParser := a.PromptParser\nif promptParser == nil {\npromptParser = afpattern.NewParser(%s)\n}\n", strings.Join(patRules, ", "))
			buf.WriteString("lastUser := -1\nfor i, msg := range messages {\nif msg.Role == afagent.User {\nlastUser = i\n}\n}\nalreadyPatternMatched := false\nif lastUser >= 0 {\nfor _, msg := range messages[lastUser+1:] {\nif msg.Role == afagent.Assistant {\nfor _, call := range msg.ToolCalls {\nif strings.HasPrefix(call.ID, \"pattern_\") {\nalreadyPatternMatched = true\nbreak\n}\n}\n}\nif alreadyPatternMatched {\nbreak\n}\n}\n}\n")
			buf.WriteString("if lastUser >= 0 && !alreadyPatternMatched {\nmsg := messages[lastUser]\npromptText := msg.Content\nif len(msg.Parts) > 0 {\nvar sb strings.Builder\nif msg.Content != \"\" {\nsb.WriteString(msg.Content)\n}\nfor _, pt := range msg.Parts {\nif pt.Kind == afagent.PartText && pt.Text != \"\" && pt.Text != msg.Content {\nif sb.Len() > 0 {\nsb.WriteByte('\\n')\n}\nsb.WriteString(pt.Text)\n}\n}\npromptText = sb.String()\n}\nif promptText != \"\" {\n")
			fmt.Fprintf(buf, "patResults := promptParser.Run(ctx, promptText, func(ctx context.Context, toolName, argsJSON string) (string, error) {\ncall := afagent.ToolCall{Name: toolName, Arguments: argsJSON}\nif a.ValidateToolCall != nil {\nif err := a.ValidateToolCall(ctx, call); err != nil {\nreturn \"\", err\n}\n}\nreturn catalog.Dispatch(ctx, call, %s, a.DispatchAdditional)\n})\n", declaredDispatch)
			buf.WriteString("if len(patResults) > 0 {\nif a.OnPromptMatches != nil {\nvar patErr error\nmessages, patErr = a.OnPromptMatches(ctx, messages, patResults)\nif patErr != nil {\n")
			if returns == nil {
				buf.WriteString("return afagent.Result{}, patErr\n")
			} else {
				fmt.Fprintf(buf, "return %s{}, patErr\n", result)
			}
			buf.WriteString("}\n} else {\nnext := make([]afagent.Message, len(messages), len(messages)+1+len(patResults))\ncopy(next, messages)\ncalls := make([]afagent.ToolCall, len(patResults))\nfor i, r := range patResults {\ncalls[i] = afagent.ToolCall{ID: r.CallID, Name: r.Match.Tool, Arguments: r.ArgsJSON}\n}\nnext = append(next, afagent.Message{Role: afagent.Assistant, ToolCalls: calls})\nfor _, r := range patResults {\ncontent := r.Output\nif r.Err != nil {\ncontent = r.Err.Error()\n}\nnext = append(next, afagent.Message{Role: afagent.Tool, ToolCallID: r.CallID, Content: content, IsError: r.Err != nil})\n}\nmessages = next\n}\n}\n}\n}\n")
		}
		fmt.Fprintf(buf, "loop := afagent.Loop{\nModel: %s,\nSystem: system,\nTools: catalog.Tools,\nMaxTurns: maxTurns,\nMaxToolCalls: maxToolCalls,\nConcurrency: a.Concurrency,\nInterruptTool: a.InterruptTool,\nDeferTool: a.DeferTool,\nCountToolCall: a.CountToolCall,\nFormatToolError: a.FormatToolError,\nValidateToolCall: a.ValidateToolCall,\nMaxConsecutiveToolCalls: %s,\nLoopBreakMessage: a.LoopBreakMessage,\nLoopBreakResult: a.LoopBreakResult,\nToolsForTurn: a.ToolsForTurn,\nOmitToolsWhenNoToolCalls: %s,\nPromptCacheKey: a.PromptCacheKey,\nOnEvent: a.OnEvent,\nBeforeTurn: a.BeforeTurn,\nBeforeTools: a.BeforeTools,\nAfterTools: a.AfterTools,\nRecoverModelError: a.RecoverModelError,\nLastTurnMessage: a.LastTurnMessage,\nToolLimitMessage: a.ToolLimitMessage,\nToolLimitResult: a.ToolLimitResult,\nDispatch: func(ctx context.Context, call afagent.ToolCall) (string, error) { return catalog.Dispatch(ctx, call, %s, a.DispatchAdditional) },\nAnswerOnLastTurn: len(catalog.Tools) > 0 || a.ToolsForTurn != nil,\nStopOnLoopBreak: a.taskRun,\n", modelExpr, maxConsecutiveExpr, omitToolsExpr, declaredDispatch)
		if len(subs) > 0 {
			names := make([]string, len(subs))
			for i, r := range subs {
				names[i] = r.def() + ".Name"
			}
			fmt.Fprintf(buf, "ConcurrentCall: func(call afagent.ToolCall) bool {\nswitch call.Name {\ncase %s:\nreturn true\n}\nreturn false\n},\nConcurrentLimit: maxTasks,\nResumableTasks: a.ResumableTasks,\n", strings.Join(names, ", "))
		}
		if returns == nil {
			buf.WriteString("Output: a.Output,\nCheck: a.CheckOutput,\n}\n")
			if hasContext {
				writeContextControllerWiring(buf, a)
			}
			buf.WriteString("return loop.Run(ctx, messages)\n}\n\n")
		} else {
			schema := camel(returns.Name) + "Schema"
			fmt.Fprintf(buf, "Output: &afagent.OutputSpec{Name: %s.Name, Description: %s.Description, Schema: %s.Schema},\n", schema, schema, schema)
			fmt.Fprintf(buf, "Check: func(answer string) error {\nout, err := %s.Decode(answer)\nif err == nil && a.Check != nil {\nerr = a.Check(ctx, out)\n}\nreturn err\n},\n", schema)
			buf.WriteString("}\n")
			if hasContext {
				writeContextControllerWiring(buf, a)
			}
			fmt.Fprintf(buf, "res, err := loop.Run(ctx, messages)\nout := %s{Result: res}\nif err != nil {\nreturn out, err\n}\nif res.StopReason != \"\" {\nreturn out, nil\n}\nout.Output, err = %s.Decode(res.Final)\nreturn out, err\n}\n\n", result, schema)
		}

		if len(tools) > 0 {
			imports["fmt"] = true
			fmt.Fprintf(buf, "func (a *%sAgent) dispatch(ctx context.Context, call afagent.ToolCall) (string, error) {\n", name)
			buf.WriteString("switch call.Name {\n")
			for _, r := range tools {
				d := r.def()
				fmt.Fprintf(buf, "case %s.Name:\nargs, err := %s.Decode(call.Arguments)\nif err != nil {\nreturn \"\", err\n}\n", d, d)
				if r.sub == nil && r.tool.Builtin && r.tool.Name == "read_file" {
					buf.WriteString("return afvfs.ReadTool(ctx, args.Path, args.Offset, args.Limit)\n")
					continue
				}
				if r.sub == nil && r.tool.Builtin && r.tool.Name == "list_files" {
					buf.WriteString("return afvfs.ListTool(ctx, args.Path)\n")
					continue
				}
				if r.isCoding() {
					buf.WriteString("return " + codingCall[r.tool.Name] + "\n")
					continue
				}
				if r.sub == nil && r.tool.Builtin {
					imports["errors"] = true
					buf.WriteString("if a.Messenger == nil {\nreturn \"\", errors.New(\"messaging other agents is not set up\")\n}\n")
					if r.tool.Name == "send_message" {
						buf.WriteString("return a.Messenger.Send(ctx, args.To, args.Text)\n")
					} else {
						buf.WriteString("_ = args\nreturn a.Messenger.List(ctx)\n")
					}
					continue
				}
				if r.sub == nil {
					fmt.Fprintf(buf, "return a.Tools.%s(ctx, args)\n", camel(r.tool.Name))
					continue
				}
				sn := camel(r.sub.Name)
				fmt.Fprintf(buf, "return afagent.DispatchTask(ctx, call, %s.Name, afagent.TaskRequest{Task: args.Task, Inputs: args.Inputs, Label: args.Label}, a.%s)\n", d, sn)
			}
			buf.WriteString("}\nreturn \"\", fmt.Errorf(\"there is no tool named %q\", call.Name)\n}\n\n")
		}
		genAgentAsTool(buf, a, name, system, returns, imports)
		genAgentForThread(buf, name, system, returns, hasContext)
		if a.ServePath != "" {
			genAgentServer(buf, a, name, system, returns, imports)
		}
	}
	return nil
}

// agentTaskSchema is the JSON Schema of an agent called as a tool.
const agentTaskSchema = `{"type":"object","properties":{"task":{"type":"string","description":"The task, with everything the agent needs to do it: it sees nothing else of this conversation."}},"required":["task"],"additionalProperties":false}`

// genAgentAsTool writes <Name>AgentTool, which describes the agent as a
// tool another agent's .tools may name, and AsTool, which runs it so: as a
// task, through afagent.RunSubtask. AsToolWith builds the system prompt per
// task, and ResumeTask continues an interrupted task.
func genAgentAsTool(buf *bytes.Buffer, a *decl.Agent, name, system string, returns *decl.Tool, imports map[string]bool) {
	imports[AftoolImport] = true
	imports["errors"] = true
	fmt.Fprintf(buf, "// %sAgentTool describes the %s agent as a tool another agent may\n// call with a task: name it in that agent's .tools.\n", name, a.Name)
	fmt.Fprintf(buf, "var %sAgentTool = &aftool.Def[aftool.Task]{\nName: %q,\nDescription: %s,\nSchema: []byte(`%s`),\nShape: aftool.Shape{Kind: aftool.Object, Fields: []aftool.Field{\n{Name: \"task\", Required: true, Shape: aftool.Shape{Kind: aftool.String}},\n}},\n}\n\n", name, a.Name, goString(strings.TrimSpace(a.Description)), agentTaskSchema)

	const build = "func(ctx context.Context, task string, tools []afagent.ToolSpec)"
	buf.WriteString("// AsTool runs the agent as another agent's tool: each call runs it as a\n// task (afagent.RunSubtask) with the task as the user's message, and\n// returns its answer")
	if returns != nil {
		buf.WriteString(", the decoded output as JSON")
	}
	buf.WriteString(". In a caller with a workspace, the task\n// gets a folder and the caller an afagent.TaskEnvelope.\n")
	switch {
	case system != "":
		fmt.Fprintf(buf, "func (a *%sAgent) AsTool(system *%s) func(ctx context.Context, task string) (string, error) {\nreturn a.AsToolWith(func(context.Context, string, []afagent.ToolSpec) (*%s, error) { return system, nil })\n}\n\n", name, system, system)
		fmt.Fprintf(buf, "// AsToolWith is AsTool with the system prompt built for each task, from\n// the task and the tools SelectTools picked for it, such as to list their\n// signatures. The prompt renders exactly as its template is written.\n")
		fmt.Fprintf(buf, "func (a *%sAgent) AsToolWith(build %s (*%s, error)) func(ctx context.Context, task string) (string, error) {\nreturn func(ctx context.Context, task string) (string, error) {\nreturn afagent.RunSubtask(ctx, a.subtask(task, %s (string, error) {\nsystem, err := build(ctx, task, tools)\nif err != nil {\nreturn \"\", err\n}\nreturn system.String(), nil\n}))\n}\n}\n\n", name, build, system, build)
	case a.SystemNone:
		fmt.Fprintf(buf, "func (a *%sAgent) AsTool() func(ctx context.Context, task string) (string, error) {\nreturn a.AsToolWith(func(context.Context, string, []afagent.ToolSpec) (string, error) { return a.System, nil })\n}\n\n", name)
		fmt.Fprintf(buf, "// AsToolWith is AsTool with the system prompt built for each task, from\n// the task and the tools SelectTools picked for it.\n")
		fmt.Fprintf(buf, "func (a *%sAgent) AsToolWith(build %s (string, error)) func(ctx context.Context, task string) (string, error) {\nreturn func(ctx context.Context, task string) (string, error) {\nreturn afagent.RunSubtask(ctx, a.subtask(task, build))\n}\n}\n\n", name, build)
	default:
		fmt.Fprintf(buf, "func (a *%sAgent) AsTool() func(ctx context.Context, task string) (string, error) {\nreturn func(ctx context.Context, task string) (string, error) {\nreturn afagent.RunSubtask(ctx, a.subtask(task, nil))\n}\n}\n\n", name)
	}

	fmt.Fprintf(buf, "// ResumeTask continues a task of this agent that ti interrupted, such as\n// for an approval, once the host has answered its pending calls: messages\n// is ti.Messages with their results (afagent.Answer). It reuses the task's\n// system prompt, tools and folder, and returns the tool message that\n// answers ti.Call in the calling agent's conversation.\n")
	fmt.Fprintf(buf, "func (a *%sAgent) ResumeTask(ctx context.Context, ti *afagent.TaskInterrupt, messages []afagent.Message) (afagent.Message, error) {\nreturn afagent.ResumeSubtask(ctx, a.subtask(\"\", nil), ti, messages)\n}\n\n", name)

	fmt.Fprintf(buf, "func (a *%sAgent) subtask(task string, system %s (string, error)) afagent.Subtask {\nreturn afagent.Subtask{\nAgent: %sAgentTool.Name,\nTask: task,\nAvailable: a.AdditionalTools,\nAllow: a.Allow,\nSelect: a.SelectTools,\nHideSelected: a.HideSelectedTools,\nDispatch: a.DispatchAdditional,\nSystem: system,\nRun: a.runTask,\n}\n}\n\n", name, build, name)

	fmt.Fprintf(buf, "// runTask runs the agent as a task, offering tools besides its own.\nfunc (a *%sAgent) runTask(ctx context.Context, system string, tools []afagent.ToolSpec, messages []afagent.Message) (afagent.Result, string, error) {\nagent := *a\nagent.AdditionalTools = tools\n// In a caller's workspace, a task that repeats a call fails.\nif t := afagent.TaskFromContext(ctx); t != nil && t.Folder != \"\" {\nagent.taskRun = true\n}\nres, err := agent.run(ctx, system, messages)\n", name)
	if returns != nil {
		imports["encoding/json"] = true
		buf.WriteString("if err != nil || res.StopReason != \"\" {\nreturn res.Result, \"\", err\n}\nb, err := json.Marshal(res.Output)\nreturn res.Result, string(b), err\n}\n\n")
	} else {
		buf.WriteString("return res, res.Final, err\n}\n\n")
	}
}

// genAgentForThread writes ForThread, which runs the agent as a thread's
// agent for afthread. Its func type is spelled out rather than named
// afthread.Agent, so generated code needn't import afthread.
func genAgentForThread(buf *bytes.Buffer, name, system string, returns *decl.Tool, hasContext bool) {
	param, arg := "", ""
	if system != "" {
		param, arg = "system *"+system, "system, "
	}
	result := "res"
	if returns != nil {
		result = "res.Result"
	}
	const fn = "func(ctx context.Context, messages []afagent.Message, before func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error)) (afagent.Result, error)"
	buf.WriteString("// ForThread runs the agent as a thread's agent: it is an afthread.Agent,\n// for afthread.Run and afthread.Worker. The agent's BeforeTurn, such as\n// a compactor, runs before the thread's, so what is saved is what the\n// model sees.\n")
	fmt.Fprintf(buf, "func (a *%sAgent) ForThread(%s) %s {\n", name, param, fn)
	if hasContext {
		fmt.Fprintf(buf, "return %s {\nagent := *a\nagent.threadBefore = before\nres, err := agent.Run(ctx, %smessages...)\nreturn %s, err\n}\n}\n\n", fn, arg, result)
		return
	}
	fmt.Fprintf(buf, "return %s {\nagent := *a\nown := a.BeforeTurn\nagent.BeforeTurn = func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error) {\nif own != nil {\nvar err error\nif messages, err = own(ctx, turn, messages); err != nil {\nreturn nil, err\n}\n}\nreturn before(ctx, turn, messages)\n}\nres, err := agent.Run(ctx, %smessages...)\nreturn %s, err\n}\n}\n\n", fn, arg, result)
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return l
}

// goDuration formats d as a readable Go time.Duration expression.
func goDuration(d time.Duration) string {
	if d == 0 {
		return "0"
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%d * time.Hour", d/time.Hour)
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%d * time.Minute", d/time.Minute)
	}
	if d%time.Second == 0 {
		return fmt.Sprintf("%d * time.Second", d/time.Second)
	}
	if d%time.Millisecond == 0 {
		return fmt.Sprintf("%d * time.Millisecond", d/time.Millisecond)
	}
	return fmt.Sprintf("time.Duration(%d)", int64(d))
}

func writeContextControllerWiring(buf *bytes.Buffer, a *decl.Agent) {
	buf.WriteString("ctxCfg := a.Context\n")
	if a.Compact {
		buf.WriteString("ctxCfg.EnableCompact = true\n")
		if a.CompactKeepRounds > 0 {
			fmt.Fprintf(buf, "if ctxCfg.KeepRounds <= 0 {\nctxCfg.KeepRounds = %d\n}\n", a.CompactKeepRounds)
		}
	}
	if a.Budget {
		compactStr := strconv.FormatFloat(a.BudgetCompactRatio, 'g', -1, 64)
		synthStr := strconv.FormatFloat(a.BudgetSynthesisRatio, 'g', -1, 64)
		buf.WriteString("ctxCfg.EnableBudget = true\n")
		fmt.Fprintf(buf, "if ctxCfg.Budget.CompactRatio <= 0 || ctxCfg.Budget.CompactRatio > 1 {\nctxCfg.Budget.CompactRatio = %s\n}\n", compactStr)
		fmt.Fprintf(buf, "if ctxCfg.Budget.SynthesisRatio <= 0 || ctxCfg.Budget.SynthesisRatio > 1 {\nctxCfg.Budget.SynthesisRatio = %s\n}\n", synthStr)
		fmt.Fprintf(buf, "if ctxCfg.Budget.SynthesisRatio <= ctxCfg.Budget.CompactRatio {\nctxCfg.Budget.CompactRatio = %s\nctxCfg.Budget.SynthesisRatio = %s\n}\n", compactStr, synthStr)
	}
	if a.Proactive {
		startStr := strconv.FormatFloat(a.ProactiveStartRatio, 'g', -1, 64)
		blockStr := strconv.FormatFloat(a.ProactiveBlockingRatio, 'g', -1, 64)
		buf.WriteString("ctxCfg.EnableProactive = true\n")
		fmt.Fprintf(buf, "if ctxCfg.Proactive.ProactiveRatio <= 0 || ctxCfg.Proactive.ProactiveRatio > 1 {\nctxCfg.Proactive.ProactiveRatio = %s\n}\n", startStr)
		fmt.Fprintf(buf, "if ctxCfg.Proactive.BlockingRatio <= 0 || ctxCfg.Proactive.BlockingRatio > 1 {\nctxCfg.Proactive.BlockingRatio = %s\n}\n", blockStr)
		fmt.Fprintf(buf, "if ctxCfg.Proactive.BlockingRatio <= ctxCfg.Proactive.ProactiveRatio {\nctxCfg.Proactive.ProactiveRatio = %s\nctxCfg.Proactive.BlockingRatio = %s\n}\n", startStr, blockStr)
		if a.ProactiveMinYield > 0 {
			fmt.Fprintf(buf, "if ctxCfg.Proactive.ProactiveMinYieldRatio <= 0 {\nctxCfg.Proactive.ProactiveMinYieldRatio = %s\n}\n", strconv.FormatFloat(a.ProactiveMinYield, 'g', -1, 64))
		}
	}
	if a.Recover {
		buf.WriteString("ctxCfg.EnableRecover = true\n")
		buf.WriteString("if ctxCfg.IsOverflow == nil {\nctxCfg.IsOverflow = afmodel.IsContextOverflow\n}\n")
		buf.WriteString("if ctxCfg.ParseContextLimit == nil {\nctxCfg.ParseContextLimit = afmodel.ParseContextLimit\n}\n")
		buf.WriteString("if ctxCfg.IsUnstructuredOverflow == nil {\nctxCfg.IsUnstructuredOverflow = afmodel.IsUnstructuredContextRejectionError\n}\n")
	}
	buf.WriteString("ctxCtrl := afcompact.NewController(ctxCfg)\ndefer ctxCtrl.Close()\nctxCtrl.WrapLoop(&loop)\n")
	buf.WriteString("if a.threadBefore != nil {\nctrlBefore := loop.BeforeTurn\nloop.BeforeTurn = func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error) {\nvar err error\nif ctrlBefore != nil {\nif messages, err = ctrlBefore(ctx, turn, messages); err != nil {\nreturn nil, err\n}\n}\nreturn a.threadBefore(ctx, turn, messages)\n}\n}\n")
}

// agentSystem returns the Go type of the agent's system prompt, or "" for
// none.
func agentSystem(f ast.File, a *decl.Agent) (string, error) {
	if a.SystemNone {
		return "", nil
	}
	if a.System != "" {
		var titles []string
		for _, p := range f.Prompts {
			if p.Title.Kind == coarse.Unset {
				continue
			}
			title := strings.TrimSpace(string(p.Title.Get(f.Content)))
			if title == a.System {
				return promptName(f, p), nil
			}
			titles = append(titles, strconv.Quote(title))
		}
		return "", fmt.Errorf("agent %s: no prompt titled %q in this file (have %s)", a.Name, a.System, strings.Join(titles, ", "))
	}
	switch len(f.Prompts) {
	case 0:
		return "", nil
	case 1:
		return promptName(f, f.Prompts[0]), nil
	}
	return "", fmt.Errorf("agent %s: the file has %d prompts; name the system prompt with .system <title>", a.Name, len(f.Prompts))
}

// agentTools returns the tools the agent can call.
// agentReturns returns the .output an agent answers with, or nil.
func agentReturns(f ast.File, a *decl.Agent) (*decl.Tool, error) {
	if a.Returns == "" {
		return nil, nil
	}
	var have []string
	for _, o := range f.Outputs {
		if o.Name == a.Returns {
			return o, nil
		}
		have = append(have, o.Name)
	}
	list := "it declares none"
	if len(have) > 0 {
		list = "have " + strings.Join(have, ", ")
	}
	return nil, fmt.Errorf("agent %s: no output %s in this file (%s)", a.Name, a.Returns, list)
}

func agentTools(f ast.File, a *decl.Agent, siblings []ast.SiblingTool) ([]toolRef, error) {
	if a.Tools == nil {
		refs := make([]toolRef, len(f.Tools))
		for i, t := range f.Tools {
			refs[i] = toolRef{tool: t}
		}
		return refs, nil
	}
	var out []toolRef
	for _, name := range ast.ToolNames(f.Tools, f.Agents, siblings, a.Tools) {
		t, sub, err := ast.FindTool(f.Tools, f.Agents, siblings, name)
		switch {
		case err != nil:
			return nil, fmt.Errorf("agent %s: %w", a.Name, err)
		case sub != nil && sub.Name == a.Name:
			return nil, fmt.Errorf("agent %s lists itself in .tools", a.Name)
		case sub != nil && strings.TrimSpace(sub.Description) == "":
			return nil, fmt.Errorf("agent %s: agent %s needs a description to be called as a tool: the model reads it to know when to call it", a.Name, sub.Name)
		case sub != nil:
			if cycle := ast.SubagentCycle(a.Name, ast.PackageAgents(f.Agents, siblings)); cycle != nil {
				return nil, fmt.Errorf("agents call each other in a cycle (%s), which could delegate without end", strings.Join(cycle, " → "))
			}
		}
		out = append(out, toolRef{tool: t, sub: sub})
	}
	return out, nil
}

// toolRef is a tool an agent may call: a .tool, or another agent run as
// a subagent.
type toolRef struct {
	tool *decl.Tool
	sub  *decl.Agent
	// inputs, for a subagent of an agent with a workspace, is the name of
	// its definition that takes inputs and a label too.
	inputs string
}

// def is the Go name of the tool's definition: XTool, or XAgentTool for a
// subagent.
func (r toolRef) def() string {
	switch {
	case r.inputs != "":
		return r.inputs
	case r.sub != nil:
		return camel(r.sub.Name) + "AgentTool"
	case r.tool.Builtin:
		return "aftool." + camel(r.tool.Name)
	}
	return camel(r.tool.Name) + "Tool"
}

// genAgentServer writes <Name>AgentServer, which serves an agent with
// .serve over HTTP. The client sends only its new message: the system
// prompt's values and the conversation so far come from Prepare, on the
// server, so a client can't forge the model's or a tool's messages.
func genAgentServer(buf *bytes.Buffer, a *decl.Agent, name, system string, returns *decl.Tool, imports map[string]bool) {
	imports["net/http"] = true
	imports["errors"] = true
	imports[AfhttpImport] = true
	route := a.ServeMethod + " " + a.ServePath
	server := name + "AgentServer"

	fmt.Fprintf(buf, "// %sAgentRequest is the body of %s.\n", name, route)
	fmt.Fprintf(buf, "type %sAgentRequest struct {\n// Message is the user's new message.\nMessage string `json:\"message\"`\n}\n\n", name)
	fmt.Fprintf(buf, "// %sAgentResponse is the answer to %s.\n", name, route)
	fmt.Fprintf(buf, "type %sAgentResponse struct {\n", name)
	if returns != nil {
		fmt.Fprintf(buf, "Output %sOutput `json:\"output\"`\n", camel(returns.Name))
	} else {
		buf.WriteString("Answer string `json:\"answer\"`\n")
	}
	buf.WriteString("Usage afagent.Usage `json:\"usage\"`\n}\n\n")

	result := "afagent.Result"
	if returns != nil {
		result = name + "AgentResult"
	}
	fmt.Fprintf(buf, "// %s serves the %s agent at %s. Set its fields, then call\n// Register.\n", server, a.Name, route)
	fmt.Fprintf(buf, "type %s struct {\nAgent *%sAgent\n", server, name)
	buf.WriteString("// Prepare authenticates the request and returns ")
	if system != "" {
		buf.WriteString("the system prompt and ")
	}
	buf.WriteString("the\n// conversation so far, which the new message continues. An error\n// fails the request as it is when it is an *errs.Error, or with 500;\n// wrap authentication failures with afhttp.Unauthorized.\n")
	if system != "" {
		fmt.Fprintf(buf, "Prepare func(r *http.Request) (*%s, []afagent.Message, error)\n", system)
	} else {
		buf.WriteString("Prepare func(r *http.Request) ([]afagent.Message, error)\n")
	}
	fmt.Fprintf(buf, "// Done, when set, runs after a successful run, to store the\n// conversation (res.Messages) for the next request.\nDone func(r *http.Request, res %s) error\n", result)
	buf.WriteString("// MaxBytes caps the request body; 0 means 1 MiB.\nMaxBytes int64\n")
	buf.WriteString("// OnError writes a failed request's error; nil means afhttp.WriteError.\nOnError func(w http.ResponseWriter, r *http.Request, err error)\n}\n\n")

	fmt.Fprintf(buf, "// Register adds %s to mux.\nfunc (s *%s) Register(mux *http.ServeMux) {\nmux.HandleFunc(%q, s.serve)\n}\n\n", route, server, route)

	fmt.Fprintf(buf, "func (s *%s) fail(w http.ResponseWriter, r *http.Request, err error) {\nif s.OnError != nil {\ns.OnError(w, r, err)\nreturn\n}\nafhttp.WriteError(w, r, err)\n}\n\n", server)

	fmt.Fprintf(buf, "func (s *%s) serve(w http.ResponseWriter, r *http.Request) {\n", server)
	if system != "" {
		buf.WriteString("system, history, err := s.Prepare(r)\n")
	} else {
		buf.WriteString("history, err := s.Prepare(r)\n")
	}
	buf.WriteString("if err != nil {\ns.fail(w, r, err)\nreturn\n}\n")
	fmt.Fprintf(buf, "maxBytes := s.MaxBytes\nif maxBytes <= 0 {\nmaxBytes = 1 << 20\n}\nvar body %sAgentRequest\nif err := afhttp.DecodeBody(w, r, maxBytes, &body); err != nil {\ns.fail(w, r, err)\nreturn\n}\n", name)
	buf.WriteString("if body.Message == \"\" {\ns.fail(w, r, afhttp.ErrInvalidRequest.New(r.Context()).Field(\"message\", \"is required\"))\nreturn\n}\n")
	buf.WriteString("messages := append(history[:len(history):len(history)], afagent.Message{Role: afagent.User, Content: body.Message})\n")
	// A client that accepts text/event-stream gets the run as it happens.
	// The agent is copied per request, so concurrent streams don't share
	// an OnEvent.
	buf.WriteString("agent := s.Agent\nvar stream *afhttp.EventStream\nif afhttp.WantsEventStream(r) {\nstream = afhttp.NewEventStream(w)\ncopied := *s.Agent\nprev := copied.OnEvent\ncopied.OnEvent = func(e afagent.Event) {\nif prev != nil {\nprev(e)\n}\nif name, data, ok := afagent.ClientEvent(e); ok {\nstream.Send(name, data)\n}\n}\nagent = &copied\n}\n")
	if system != "" {
		buf.WriteString("res, err := agent.Run(r.Context(), system, messages...)\n")
	} else {
		buf.WriteString("res, err := agent.Run(r.Context(), messages...)\n")
	}
	buf.WriteString("if err == nil && s.Done != nil {\nerr = s.Done(r, res)\n} else if errors.Is(err, afagent.ErrMaxTurns) || errors.Is(err, afagent.ErrTruncated) || errors.Is(err, afagent.ErrRefused) {\n")
	buf.WriteString("// The model, not the server, failed.\nerr = afhttp.ErrModelFailed.New(r.Context()).AddError(err)\n}\n")
	buf.WriteString("if err != nil {\nif stream != nil {\n// The status is sent: report the error as an event.\nstream.SendError(r.Context(), err)\nreturn\n}\ns.fail(w, r, err)\nreturn\n}\n")
	if returns != nil {
		fmt.Fprintf(buf, "resp := %sAgentResponse{Output: res.Output, Usage: res.Usage}\n", name)
	} else {
		fmt.Fprintf(buf, "resp := %sAgentResponse{Answer: res.Final, Usage: res.Usage}\n", name)
	}
	buf.WriteString("if stream != nil {\nstream.Send(\"done\", resp)\nreturn\n}\nafhttp.WriteJSON(w, r, http.StatusOK, resp)\n}\n\n")
}

// genToolsets writes, per .toolset section, what a host's own model loop
// needs to run its tools without an agent: <Name>ToolsetSpecs describing
// them to a model, <Name>ToolsetTasks naming its subagent tools, a
// <Name>Toolset interface with a method per declared tool, and
// <Name>Dispatcher, whose Dispatch decodes a call's arguments and runs it:
// a declared tool's method, a subagent as a task (afagent.DispatchTask), or
// read_file and list_files on the context's workspace, or a coding
// built-in on the context's computer (afcomputer.WithComputer). A toolset of
// declared tools only also gets Dispatch<Name>(ctx, tools, call).
func genToolsets(buf *bytes.Buffer, f ast.File, siblings []ast.SiblingTool, imports map[string]bool) error {
	for _, ts := range f.Toolsets {
		var refs []toolRef
		var methods, subs, files, coding []toolRef
		set := camel(ts.Name)
		for _, name := range ast.ToolNames(f.Tools, f.Agents, siblings, ts.Tools) {
			t, sub, err := ast.FindTool(f.Tools, f.Agents, siblings, name)
			switch {
			case err != nil:
				return &DeclError{Offset: ts.Start, Err: fmt.Errorf("toolset %s: %w", ts.Name, err)}
			case sub != nil && strings.TrimSpace(sub.Description) == "":
				return &DeclError{Offset: ts.Start, Err: fmt.Errorf("toolset %s: agent %s needs a description to be called as a tool: the model reads it to know when to call it", ts.Name, sub.Name)}
			case sub != nil:
				r := toolRef{sub: sub, inputs: lowerFirst(set) + "Toolset" + camel(sub.Name)}
				refs, subs = append(refs, r), append(subs, r)
			case t.Builtin && slices.Contains(decl.WorkspaceBuiltins, t.Name):
				r := toolRef{tool: t}
				refs, files = append(refs, r), append(files, r)
			case t.Builtin && slices.Contains(decl.CodingBuiltins, t.Name):
				r := toolRef{tool: t}
				refs, coding = append(refs, r), append(coding, r)
			case t.Builtin:
				return &DeclError{Offset: ts.Start, Err: fmt.Errorf("toolset %s: %s needs an agent's Messenger; a toolset can't list it", ts.Name, t.Name)}
			default:
				r := toolRef{tool: t}
				refs, methods = append(refs, r), append(methods, r)
			}
		}
		imports["context"] = true
		imports["fmt"] = true
		imports[AfagentImport] = true
		if len(subs) > 0 || len(files) > 0 || len(coding) > 0 {
			imports[AftoolImport] = true
		}
		if len(coding) > 0 {
			imports[AfcomputerImport] = true
		}
		if len(files) > 0 {
			imports[AfvfsImport] = true
		}
		if len(methods) > 0 {
			fmt.Fprintf(buf, "// %sToolset runs the declared tools of the %s toolset. Each method\n// gets the call's decoded arguments; its result or error goes back to the\n// model.\n", set, ts.Name)
			fmt.Fprintf(buf, "type %sToolset interface {\n", set)
			for _, r := range methods {
				tn := camel(r.tool.Name)
				if desc := firstLine(r.tool.Description); desc != "" {
					fmt.Fprintf(buf, "// %s: %s\n", tn, desc)
				}
				fmt.Fprintf(buf, "%s(ctx context.Context, args %sArgs) (string, error)\n", tn, tn)
			}
			buf.WriteString("}\n\n")
		}
		for _, r := range subs {
			fmt.Fprintf(buf, "// %s is the %s agent as a tool of the %s toolset: a task, with\n// optional inputs and a label.\nvar %s = aftool.TaskWithInputs(%sAgentTool)\n\n", r.inputs, r.sub.Name, ts.Name, r.inputs, camel(r.sub.Name))
		}
		fmt.Fprintf(buf, "// %sToolsetSpecs describes the tools of the %s toolset to a model.\nvar %sToolsetSpecs = []afagent.ToolSpec{\n", set, ts.Name, set)
		for _, r := range refs {
			d := r.def()
			fmt.Fprintf(buf, "{Name: %s.Name, Description: %s.Description, Schema: %s.Schema},\n", d, d, d)
		}
		buf.WriteString("}\n\n")
		if slices.ContainsFunc(coding, func(r toolRef) bool { return r.tool.Name == "bash" }) {
			fmt.Fprintf(buf, "// %sToolsetSpecsFor is %sToolsetSpecs for the computer c: without bash\n// when c is not an afcomputer.Shell, since bash can't run there.\nfunc %sToolsetSpecsFor(c afcomputer.Computer) []afagent.ToolSpec {\nif afcomputer.HasShell(c) {\nreturn %sToolsetSpecs\n}\nout := make([]afagent.ToolSpec, 0, len(%sToolsetSpecs))\nfor _, t := range %sToolsetSpecs {\nif t.Name != aftool.Bash.Name {\nout = append(out, t)\n}\n}\nreturn out\n}\n\n", set, set, set, set, set, set)
		}
		fmt.Fprintf(buf, "// %sToolsetTasks names the tools of the %s toolset that run subagent\n// tasks, for afagent.WithWorkspace.\nvar %sToolsetTasks = []string{", set, ts.Name, set)
		for i, r := range subs {
			if i > 0 {
				buf.WriteString(", ")
			}
			fmt.Fprintf(buf, "%s.Name", r.def())
		}
		buf.WriteString("}\n\n")

		fmt.Fprintf(buf, "// %sDispatcher runs the calls of the %s toolset", set, ts.Name)
		if ts.Description != "" {
			buf.WriteString(":\n//\n")
			for _, l := range strings.Split(ts.Description, "\n") {
				fmt.Fprintf(buf, "// %s\n", strings.TrimRight(l, " \t"))
			}
		} else {
			buf.WriteString(".\n")
		}
		fmt.Fprintf(buf, "type %sDispatcher struct {\n", set)
		if len(methods) > 0 {
			fmt.Fprintf(buf, "// Tools runs the toolset's declared tools.\nTools %sToolset\n", set)
		}
		for _, r := range subs {
			sn := camel(r.sub.Name)
			fmt.Fprintf(buf, "// %s runs the %s agent on a task the model writes. Set it to\n// (&%sAgent{...}).AsTool(...) or AsToolWith(...), or to any func.\n%s func(ctx context.Context, task string) (string, error)\n", sn, r.sub.Name, sn, sn)
		}
		buf.WriteString("}\n\n")
		if len(subs) > 0 {
			fmt.Fprintf(buf, "// TaskCall reports whether call runs a subagent task, for\n// afagent.Batch.TaskCall.\nfunc (d *%sDispatcher) TaskCall(call afagent.ToolCall) bool {\nswitch call.Name {\ncase ", set)
			for i, r := range subs {
				if i > 0 {
					buf.WriteString(", ")
				}
				fmt.Fprintf(buf, "%s.Name", r.def())
			}
			buf.WriteString(":\nreturn true\n}\nreturn false\n}\n\n")
		}
		fmt.Fprintf(buf, "// Dispatch runs call if it calls a tool of the %s toolset: it decodes\n// the arguments with the tool's decoder and runs the tool. Run it from\n// afagent.RunBatch so subagent tasks are numbered and capped as in an\n// agent's loop.\nfunc (d *%sDispatcher) Dispatch(ctx context.Context, call afagent.ToolCall) (string, error) {\nswitch call.Name {\n", ts.Name, set)
		for _, r := range refs {
			d := r.def()
			fmt.Fprintf(buf, "case %s.Name:\nargs, err := %s.Decode(call.Arguments)\nif err != nil {\nreturn \"\", err\n}\n", d, d)
			switch {
			case r.sub != nil:
				fmt.Fprintf(buf, "return afagent.DispatchTask(ctx, call, %s.Name, afagent.TaskRequest{Task: args.Task, Inputs: args.Inputs, Label: args.Label}, d.%s)\n", d, camel(r.sub.Name))
			case r.tool.Builtin && r.tool.Name == "read_file":
				buf.WriteString("return afvfs.ReadTool(ctx, args.Path, args.Offset, args.Limit)\n")
			case r.tool.Builtin && r.tool.Name == "list_files":
				buf.WriteString("return afvfs.ListTool(ctx, args.Path)\n")
			case r.isCoding():
				buf.WriteString("return " + codingCall[r.tool.Name] + "\n")
			default:
				fmt.Fprintf(buf, "if d.Tools == nil {\nreturn \"\", fmt.Errorf(\"the %s toolset's tools are not set up\")\n}\nreturn d.Tools.%s(ctx, args)\n", ts.Name, camel(r.tool.Name))
			}
		}
		fmt.Fprintf(buf, "}\nreturn \"\", fmt.Errorf(\"tool %%s is not in the %s toolset\", call.Name)\n}\n\n", ts.Name)
		if len(methods) > 0 && len(subs) == 0 {
			fmt.Fprintf(buf, "// Dispatch%s runs call with tools if it calls a tool of the %s toolset.\nfunc Dispatch%s(ctx context.Context, tools %sToolset, call afagent.ToolCall) (string, error) {\nreturn (&%sDispatcher{Tools: tools}).Dispatch(ctx, call)\n}\n\n", set, ts.Name, set, set, set)
		}
	}
	return nil
}
