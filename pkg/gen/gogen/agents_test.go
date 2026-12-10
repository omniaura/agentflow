package gogen

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/pkg/ast"
)

func genAgentFile(t *testing.T, src string) (string, error) {
	t.Helper()
	f, err := ast.NewFile("bot.af", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err = GenFile(&buf, f, "bot")
	return buf.String(), err
}

func TestGenAgents(t *testing.T) {
	code, err := genAgentFile(t, ".title A\nHi.\n\n.title B\nYo <!name>.\n\n.tool look\n.param id\n\nLooks.\n\n.tool skip\nSkips.\n\n.agent helper\n.system B\n.tools look\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"type HelperTools interface {",
		"Look(ctx context.Context, args LookArgs) (string, error)",
		"func (a *HelperAgent) Run(ctx context.Context, system *B, messages ...afagent.Message) (afagent.Result, error)",
		"case LookTool.Name:",
		"DeferTool func(error) bool",
		"ValidateToolCall func(ctx context.Context, call afagent.ToolCall) error",
		"MaxConsecutiveToolCalls int",
		"LoopBreakMessage string",
		"LoopBreakResult  string",
		"LoopBreakMessage:",
		"LoopBreakResult:",
		"ToolsForTurn func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.ToolSpec, error)",
		"OmitToolsWhenNoToolCalls bool",
		"ToolsForTurn:",
		"OmitToolsWhenNoToolCalls:",
		"AfterTools func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error)",
		"RecoverModelError func(ctx context.Context, turn int, req afagent.Request, resp afagent.Response, err error) (afagent.ModelRecovery, error)",
		"PromptCacheKey string",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in\n%s", want, code)
		}
	}
	// .tools limits the agent to the tools it lists.
	if strings.Contains(code, "Skip(ctx") || strings.Contains(code, "case SkipTool.Name") {
		t.Errorf("agent got a tool it did not list:\n%s", code)
	}
}

func TestGenAgentWithoutPrompts(t *testing.T) {
	code, err := genAgentFile(t, ".tool look\nLooks.\n\n.agent helper\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(code, "func (a *HelperAgent) Run(ctx context.Context, messages ...afagent.Message)") {
		t.Errorf("Run should take no system prompt:\n%s", code)
	}
}

func TestGenAgentErrors(t *testing.T) {
	for _, tt := range []struct{ name, src, msg string }{
		{"unknown system", ".title A\nHi.\n\n.agent x\n.system Nope\n", "no prompt titled \"Nope\" in this file (have \"A\")"},
		{"ambiguous system", ".title A\nHi.\n\n.title B\nYo.\n\n.agent x\n", "the file has 2 prompts; name the system prompt with .system <title>"},
		{"unknown tool", ".title A\nHi.\n\n.tool look\nLooks.\n\n.agent x\n.tools find\n", "no tool or agent find in this file or the other .af files of its directory (have look, x)"},
		{"unknown output", ".title A\nHi.\n\n.output o\n.field x\n\n.agent x\n.returns p\n", "no output p in this file (have o)"},
		{"itself", ".title A\nHi.\n\n.agent x\n.tools x\n\nDoes x.\n", "agent x lists itself in .tools"},
		{"cycle", ".title A\nHi.\n\n.agent x\n.tools y\n\nDoes x.\n\n.agent y\n.tools x\n\nDoes y.\n", "agents call each other in a cycle (x → y → x)"},
		{"subagent without a description", ".title A\nHi.\n\n.agent x\n.tools y\n\n.agent y\n", "agent y needs a description to be called as a tool"},
		{"coding built-in without a computer", ".title A\nHi.\n\n.agent x\n.tools read\n", "agent x: read runs on the agent's computer: add .computer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := genAgentFile(t, tt.src)
			var de *DeclError
			if !errors.As(err, &de) || !strings.Contains(de.Error(), tt.msg) {
				t.Fatalf("got %v, want DeclError containing %q", err, tt.msg)
			}
			if de.Offset != strings.Index(tt.src, ".agent") {
				t.Fatalf("offset %d does not point at the agent", de.Offset)
			}
		})
	}
}

// send_message and list_agents are built in, unless the package declares a
// tool so named.
func TestGenAgentBuiltinMessaging(t *testing.T) {
	code, err := genAgentFile(t, ".title A\nHi.\n\n.tool look\nLooks.\n\n.agent x\n.tools look, send_message, list_agents\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Messenger afagent.Messenger",
		"{Name: aftool.SendMessage.Name, Description: aftool.SendMessage.Description, Schema: aftool.SendMessage.Schema}",
		"return a.Messenger.Send(ctx, args.To, args.Text)",
		"return a.Messenger.List(ctx)",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q", want)
		}
	}
	// The interface has only the declared tool's method.
	if strings.Contains(code, "SendMessage(ctx context.Context") || !strings.Contains(code, "Look(ctx context.Context, args LookArgs)") {
		t.Errorf("tools interface:\n%s", code)
	}
	// A declared send_message is the file's own tool.
	code, err = genAgentFile(t, ".title A\nHi.\n\n.tool send_message\n.param to Who.\nMine.\n\n.agent x\n.tools send_message\n")
	if err != nil || strings.Contains(code, "aftool.SendMessage") || strings.Contains(code, "Messenger") || !strings.Contains(code, "a.Tools.SendMessage(ctx, args)") {
		t.Errorf("declared send_message: %v\n%s", err, code)
	}
}

func TestGenAgentRuntimeDirectives(t *testing.T) {
	src := strings.Join([]string{
		".title Budget Synthesis",
		"Stop calling tools and answer now.",
		"",
		".title Turn Limit",
		"Final turn.",
		"",
		".agent chat_loop",
		".system none",
		".maxturns 20",
		".loopbreak 4",
		".omittools",
		".watchdog 90s 120s",
		".compact 2",
		".budget 0.70 0.85",
		".proactive 0.75 0.90 0.10",
		".recover",
		"Main chat loop.",
	}, "\n") + "\n"

	code, err := genAgentFile(t, src)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"time"`,
		`"github.com/omniaura/agentflow/runtime/afcompact"`,
		`"github.com/omniaura/agentflow/runtime/afmodel"`,
		"System string",
		"KeepToolsWhenNoToolCalls bool",
		"FirstChunkTimeout time.Duration",
		"StallTimeout time.Duration",
		"FirstOutputBudget func(ctx context.Context) time.Duration",
		"Context afcompact.ContextConfig",
		"func (a *ChatLoopAgent) Run(ctx context.Context, messages ...afagent.Message) (afagent.Result, error)",
		"maxConsecutive = 4",
		"OmitToolsWhenNoToolCalls: !a.KeepToolsWhenNoToolCalls",
		"firstChunk = 90 * time.Second",
		"stall = 2 * time.Minute",
		"afmodel.WatchdogFunc(model, a.FirstOutputBudget, stall)",
		"afmodel.Watchdog(model, firstChunk, stall)",
		"ctxCfg.EnableCompact = true",
		"ctxCfg.KeepRounds = 2",
		"ctxCfg.EnableBudget = true",
		"ctxCfg.Budget.CompactRatio = 0.7",
		"ctxCfg.Budget.SynthesisRatio = 0.85",
		"ctxCfg.EnableProactive = true",
		"ctxCfg.Proactive.ProactiveRatio = 0.75",
		"ctxCfg.Proactive.BlockingRatio = 0.9",
		"ctxCfg.Proactive.ProactiveMinYieldRatio = 0.1",
		"ctxCfg.EnableRecover = true",
		"ctxCfg.IsOverflow = afmodel.IsContextOverflow",
		"ctxCfg.ParseContextLimit = afmodel.ParseContextLimit",
		"ctxCfg.IsUnstructuredOverflow = afmodel.IsUnstructuredContextRejectionError",
		"ctxCtrl := afcompact.NewController(ctxCfg)",
		"defer ctxCtrl.Close()",
		"ctxCtrl.WrapLoop(&loop)",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
}

func TestGenSubagentTasks(t *testing.T) {
	src := ".title Boss\nHand work out.\n\n.title Executor\nTools you can call:\n<!tools>\n\n.tool run_code\n.param code The program.\n\nRuns code.\n\n.agent worker\n.system Executor\n.tools run_code\n\nDoes one task.\n\n.agent boss\n.system Boss\n.tools worker, read_file, list_files\n.workspace 4MiB 256\n.maxtasks 3\n\nRuns tasks.\n"
	code, err := genAgentFile(t, src)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		// The executor prompt ends with the tools, byte for byte.
		"b.WriteString(\"Tools you can call:\\n\")\n\tb.WriteString(input.Tools)\n\treturn b.String()",
		"func (a *WorkerAgent) AsToolWith(build func(ctx context.Context, task string, tools []afagent.ToolSpec) (*Executor, error)) func(ctx context.Context, task string) (string, error) {",
		"func (a *WorkerAgent) ResumeTask(ctx context.Context, ti *afagent.TaskInterrupt, messages []afagent.Message) (afagent.Message, error) {",
		"SelectTools func(ctx context.Context, task string, available []afagent.ToolSpec) ([]afagent.ToolSpec, error)",
		"HideSelectedTools bool",
		"Workspace afvfs.FS",
		"MaxTasks int",
		"var bossTaskWorker = aftool.TaskWithInputs(WorkerAgentTool)",
		"{Name: bossTaskWorker.Name, Description: bossTaskWorker.Description, Schema: bossTaskWorker.Schema},",
		"ws = afvfs.NewMemory(afvfs.Limits{MaxTotalBytes: 4194304, MaxFiles: 256})",
		"if ctx, err = afagent.WithWorkspace(ctx, ws, messages, bossTaskWorker.Name); err != nil {",
		"ResumableTasks bool",
		"ResumableTasks:  a.ResumableTasks,",
		// Only a task in a caller's workspace fails on a repeated call.
		"if t := afagent.TaskFromContext(ctx); t != nil && t.Folder != \"\" {\n\t\tagent.taskRun = true\n\t}",
		// A nil prompt of a type with no fields still renders.
		"system, err := build(ctx, task, tools)\n\t\t\tif err != nil {\n\t\t\t\treturn \"\", err\n\t\t\t}\n\t\t\treturn system.String(), nil",
		"maxTasks = 3",
		"ConcurrentLimit: maxTasks,",
		"return afagent.DispatchTask(ctx, call, bossTaskWorker.Name, afagent.TaskRequest{Task: args.Task, Inputs: args.Inputs, Label: args.Label}, a.Worker)",
		"return afvfs.ReadTool(ctx, args.Path, args.Offset, args.Limit)",
		"return afvfs.ListTool(ctx, args.Path)",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q", want)
		}
	}
	// The worker has no workspace of its own, so its tool keeps the plain
	// task schema, and it takes no MaxTasks.
	worker := code[strings.Index(code, "type WorkerAgent struct"):strings.Index(code, "var WorkerAgentTools")]
	if strings.Contains(worker, "MaxTasks int") || strings.Contains(worker, "Workspace afvfs.FS") {
		t.Errorf("worker got orchestrator fields:\n%s", worker)
	}
	// Without a workspace, a subagent tool keeps the plain task schema.
	plain, err := genAgentFile(t, ".title A\nHi.\n\n.agent x\n.tools y\n\nDoes x.\n\n.agent y\n\nDoes y.\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "TaskWithInputs") || strings.Contains(plain, "afvfs") || !strings.Contains(plain, "{Name: YAgentTool.Name,") {
		t.Errorf("an agent without a workspace changed its subagent's tool:\n%s", plain)
	}
}

func TestGenToolsetAndVerbatimSchema(t *testing.T) {
	src := ".title E\nRun.\n\n.tool run_code\n.param code The program.\n.schema {\"type\": \"object\", \"properties\": {\"code\": {\"type\": \"string\"}}, \"required\": [\"code\"]}\nRuns code.\n\n.tool other\nNot in a set.\n\n.agent code_task\n.tools run_code\n\nRuns a task.\n\n.toolset fast_code\n.tools run_code, code_task, read_file, list_files\n\nA fast turn's tools.\n\n.toolset plain\n.tools other\n"
	code, err := genAgentFile(t, src)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		// The schema exactly as written: key order, spaces, no
		// additionalProperties.
		"[]byte(`{\"type\": \"object\", \"properties\": {\"code\": {\"type\": \"string\"}}, \"required\": [\"code\"]}`),",
		"type FastCodeToolset interface {\n\t// RunCode: Runs code.\n\tRunCode(ctx context.Context, args RunCodeArgs) (string, error)\n}",
		"var fastCodeToolsetCodeTask = aftool.TaskWithInputs(CodeTaskAgentTool)",
		"var FastCodeToolsetSpecs = []afagent.ToolSpec{\n\t{Name: RunCodeTool.Name, Description: RunCodeTool.Description, Schema: RunCodeTool.Schema},\n\t{Name: fastCodeToolsetCodeTask.Name,",
		"{Name: aftool.ReadFile.Name, Description: aftool.ReadFile.Description, Schema: aftool.ReadFile.Schema},\n\t{Name: aftool.ListFiles.Name,",
		"var FastCodeToolsetTasks = []string{fastCodeToolsetCodeTask.Name}",
		"type FastCodeDispatcher struct {",
		"Tools FastCodeToolset",
		"CodeTask func(ctx context.Context, task string) (string, error)",
		"func (d *FastCodeDispatcher) TaskCall(call afagent.ToolCall) bool {",
		"func (d *FastCodeDispatcher) Dispatch(ctx context.Context, call afagent.ToolCall) (string, error) {",
		"return afagent.DispatchTask(ctx, call, fastCodeToolsetCodeTask.Name, afagent.TaskRequest{Task: args.Task, Inputs: args.Inputs, Label: args.Label}, d.CodeTask)",
		"return afvfs.ReadTool(ctx, args.Path, args.Offset, args.Limit)",
		"return afvfs.ListTool(ctx, args.Path)",
		"return \"\", fmt.Errorf(\"tool %s is not in the fast_code toolset\", call.Name)",
		// A toolset of declared tools only keeps its plain dispatch func.
		"func DispatchPlain(ctx context.Context, tools PlainToolset, call afagent.ToolCall) (string, error) {\n\treturn (&PlainDispatcher{Tools: tools}).Dispatch(ctx, call)\n}",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(code, "func DispatchFastCode(") {
		t.Error("a toolset with subagents got the plain dispatch func")
	}
	// A declared tool named like a workspace built-in runs the declared
	// implementation, not afvfs.
	shadow, err := genAgentFile(t, ".tool read_file\n.param url\nFetches a URL.\n\n.toolset s\n.tools read_file\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(shadow, "afvfs.ReadTool") || !strings.Contains(shadow, "return d.Tools.ReadFile(ctx, args)") {
		t.Errorf("a declared read_file is dispatched as the built-in:\n%s", shadow)
	}
	for _, tt := range []struct{ name, src, msg string }{
		{"unknown tool", ".toolset s\n.tools nope\n", "toolset s: no tool or agent nope"},
		{"messaging", ".toolset s\n.tools send_message\n", "toolset s: send_message needs an agent's Messenger"},
		{"agent without a description", ".agent a\n\n.toolset s\n.tools a\n", "toolset s: agent a needs a description"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := genAgentFile(t, tt.src); err == nil || !strings.Contains(err.Error(), tt.msg) {
				t.Fatalf("err = %v, want %q", err, tt.msg)
			}
		})
	}
}
