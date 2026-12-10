package decl

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// AgentDirectives are the directives allowed inside an agent section.
var AgentDirectives = []string{
	".system", ".tools", ".patterns", ".maxturns", ".maxcalls", ".returns", ".serve",
	".loopbreak", ".omittools", ".watchdog", ".compact", ".budget", ".proactive", ".recover",
	".workspace", ".maxtasks", ".computer",
}

// Agent is a parsed .agent section: a tool-calling loop over the file's
// prompts and tools.
//
//	.agent support
//	.system Support Agent
//	.tools lookup_order, offer_refund
//	.maxturns 8
//	Answers customer questions about their orders.
//
// Without .system, the system prompt is the file's only .title prompt, if it
// has exactly one. Use .system none to supply a runtime System string instead
// of binding a prompt in this file. Without .tools, the agent can call every
// tool declared in the file. With .returns, its final answer is the named
// .output. With .serve METHOD /path, it is also served over HTTP.
type Agent struct {
	Name string
	// System is the title of the system prompt, or "" when inferred or SystemNone.
	System string
	// SystemNone, from .system none, leaves the system prompt to a runtime
	// string field on the generated agent struct instead of a .title prompt.
	SystemNone bool
	// Tools are the tool names, or nil for every tool in the file.
	Tools []string
	// Patterns are the prompt-matching .pattern names evaluated before turn 0
	// to trigger deterministic tool calls.
	Patterns []string
	MaxTurns int
	// MaxToolCalls, from .maxcalls, bounds the tool calls of a run; 0 means
	// no bound.
	MaxToolCalls int
	// LoopBreak, from .loopbreak, bounds consecutive identical single-tool
	// calls before forcing a synthesis turn; 0 means disabled by default.
	LoopBreak int
	// OmitTools, from .omittools, clears Request.Tools on no-tool synthesis turns.
	OmitTools bool
	// WatchdogFirstChunk and WatchdogStall, from .watchdog <first> <stall>,
	// wrap the agent's model in an afmodel.Watchdog stream timeout guard.
	WatchdogFirstChunk time.Duration
	WatchdogStall      time.Duration
	// Compact and CompactKeepRounds, from .compact [keep_rounds], enable
	// mid-turn tool-history compaction retaining the most recent rounds.
	Compact           bool
	CompactKeepRounds int
	// Budget, BudgetCompactRatio, and BudgetSynthesisRatio, from
	// .budget <compact_ratio> <synthesis_ratio>, enable pre-turn context-window
	// budgeting.
	Budget               bool
	BudgetCompactRatio   float64
	BudgetSynthesisRatio float64
	// Proactive, ProactiveStartRatio, ProactiveBlockingRatio, and
	// ProactiveMinYield, from .proactive <start> <blocking> [min_yield], enable
	// background async snapshot compaction.
	Proactive              bool
	ProactiveStartRatio    float64
	ProactiveBlockingRatio float64
	ProactiveMinYield      float64
	// Recover, from .recover, enables one-shot emergency compaction and
	// provider context-overflow recovery.
	Recover bool
	// Workspace, from .workspace [max_bytes [max_files]], gives each run a
	// workspace: an in-memory one bounded by WorkspaceBytes and
	// WorkspaceFiles (0 for afvfs's defaults) unless the host supplies its
	// own. Its subagents run as tasks with folders in it.
	Workspace      bool
	WorkspaceBytes int64
	WorkspaceFiles int
	// MaxTasks, from .maxtasks, is how many subagent tasks of one turn run
	// at once.
	MaxTasks int
	// Computer, from .computer, gives the agent a Computer field: the
	// machine its coding built-ins (CodingBuiltins) run on. With .computer
	// virtual [size [files]], ComputerVirtual is set and the agent defaults
	// to an in-memory computer bounded by ComputerBytes and ComputerFiles
	// (0 for afvfs's defaults) when the host leaves the field nil.
	Computer        bool
	ComputerVirtual bool
	ComputerBytes   int64
	ComputerFiles   int
	// Returns names the .output the final answer must be, or "" for text.
	Returns string
	// ServeMethod and ServePath are the HTTP route of .serve, if any.
	ServeMethod, ServePath string
	Description            string
	Start, End             int
}

// ParseAgent parses the agent section src[start:end], whose first line is
// its .agent line.
func ParseAgent(src []byte, start, end int) (*Agent, error) {
	a := &Agent{Start: start, End: end}
	header, i := line(src, start, end)
	a.Name = strings.TrimSpace(strings.TrimPrefix(header, ".agent"))
	if !toolNameRE.MatchString(a.Name) {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("agent name %q must be 1-64 letters, digits, '_' or '-'", a.Name)}
	}
	var desc []string
	for i < end {
		off := i
		var l string
		l, i = line(src, i, end)
		b := []byte(l)
		switch {
		case hasDirective(b, ".system"):
			sys := strings.TrimSpace(strings.TrimPrefix(l, ".system"))
			if sys == "" {
				return nil, &Error{Offset: off, Msg: ".system needs the title of a prompt in this file, or none"}
			}
			if sys == "none" {
				a.SystemNone = true
				a.System = ""
			} else {
				a.SystemNone = false
				a.System = sys
			}
		case hasDirective(b, ".tools"):
			if strings.Trim(strings.TrimPrefix(l, ".tools"), ", \t") == "" {
				return nil, &Error{Offset: off, Msg: ".tools needs tool names; leave it out to use every tool in the file"}
			}
			names, err := parseToolNames(strings.TrimPrefix(l, ".tools"), a.Tools, off)
			if err != nil {
				return nil, err
			}
			a.Tools = names
		case hasDirective(b, ".computer"):
			if err := a.parseComputer(strings.Fields(strings.TrimPrefix(l, ".computer")), off); err != nil {
				return nil, err
			}
		case hasDirective(b, ".patterns"):
			names := strings.FieldsFunc(strings.TrimPrefix(l, ".patterns"), func(r rune) bool { return r == ' ' || r == '\t' || r == ',' })
			if len(names) == 0 {
				return nil, &Error{Offset: off, Msg: ".patterns needs pattern names"}
			}
			for _, n := range names {
				if !toolNameRE.MatchString(n) {
					return nil, &Error{Offset: off, Msg: fmt.Sprintf(".patterns: %q is not a pattern name", n)}
				}
				for _, prev := range a.Patterns {
					if prev == n {
						return nil, &Error{Offset: off, Msg: fmt.Sprintf(".patterns lists %s twice", n)}
					}
				}
				a.Patterns = append(a.Patterns, n)
			}
		case hasDirective(b, ".returns"):
			a.Returns = strings.TrimSpace(strings.TrimPrefix(l, ".returns"))
			if !toolNameRE.MatchString(a.Returns) {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".returns needs the name of an .output in this file, got %q", a.Returns)}
			}
		case hasDirective(b, ".serve"):
			fields := strings.Fields(strings.TrimPrefix(l, ".serve"))
			if len(fields) != 2 || (fields[0] != "POST" && fields[0] != "PUT") || !strings.HasPrefix(fields[1], "/") {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".serve needs POST or PUT and a path, such as .serve POST /support/chat; got %q", strings.TrimSpace(strings.TrimPrefix(l, ".serve")))}
			}
			a.ServeMethod, a.ServePath = fields[0], fields[1]
		case hasDirective(b, ".maxcalls"):
			v := strings.TrimSpace(strings.TrimPrefix(l, ".maxcalls"))
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".maxcalls needs a positive integer, got %q", v)}
			}
			a.MaxToolCalls = n
		case hasDirective(b, ".maxturns"):
			v := strings.TrimSpace(strings.TrimPrefix(l, ".maxturns"))
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".maxturns needs a positive integer, got %q", v)}
			}
			a.MaxTurns = n
		case hasDirective(b, ".loopbreak"):
			v := strings.TrimSpace(strings.TrimPrefix(l, ".loopbreak"))
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".loopbreak needs a positive integer, got %q", v)}
			}
			a.LoopBreak = n
		case hasDirective(b, ".omittools"):
			if rest := strings.TrimSpace(strings.TrimPrefix(l, ".omittools")); rest != "" {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".omittools takes no arguments, got %q", rest)}
			}
			a.OmitTools = true
		case hasDirective(b, ".watchdog"):
			fields := strings.Fields(strings.TrimPrefix(l, ".watchdog"))
			if len(fields) != 2 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".watchdog needs <first_chunk> <stall> durations, such as .watchdog 90s 120s; got %q", strings.TrimSpace(strings.TrimPrefix(l, ".watchdog")))}
			}
			first, err1 := time.ParseDuration(fields[0])
			stall, err2 := time.ParseDuration(fields[1])
			if err1 != nil || err2 != nil || first < 0 || stall < 0 || (first == 0 && stall == 0) {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".watchdog needs non-negative durations with at least one positive, got %q", strings.TrimSpace(strings.TrimPrefix(l, ".watchdog")))}
			}
			a.WatchdogFirstChunk = first
			a.WatchdogStall = stall
		case hasDirective(b, ".compact"):
			fields := strings.Fields(strings.TrimPrefix(l, ".compact"))
			if len(fields) > 1 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".compact takes an optional positive keep_rounds integer, got %q", strings.TrimSpace(strings.TrimPrefix(l, ".compact")))}
			}
			keep := 2
			if len(fields) == 1 {
				n, err := strconv.Atoi(fields[0])
				if err != nil || n < 1 {
					return nil, &Error{Offset: off, Msg: fmt.Sprintf(".compact keep_rounds must be a positive integer, got %q", fields[0])}
				}
				keep = n
			}
			a.Compact = true
			a.CompactKeepRounds = keep
		case hasDirective(b, ".budget"):
			fields := strings.Fields(strings.TrimPrefix(l, ".budget"))
			if len(fields) != 2 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".budget needs <compact_ratio> <synthesis_ratio>, such as .budget 0.70 0.85; got %q", strings.TrimSpace(strings.TrimPrefix(l, ".budget")))}
			}
			compactRatio, err1 := strconv.ParseFloat(fields[0], 64)
			synthRatio, err2 := strconv.ParseFloat(fields[1], 64)
			if err1 != nil || err2 != nil || math.IsNaN(compactRatio) || math.IsInf(compactRatio, 0) || math.IsNaN(synthRatio) || math.IsInf(synthRatio, 0) || compactRatio <= 0 || synthRatio <= compactRatio || synthRatio > 1 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".budget needs 0 < compact_ratio < synthesis_ratio <= 1, got %q", strings.TrimSpace(strings.TrimPrefix(l, ".budget")))}
			}
			a.Budget = true
			a.BudgetCompactRatio = compactRatio
			a.BudgetSynthesisRatio = synthRatio
		case hasDirective(b, ".proactive"):
			fields := strings.Fields(strings.TrimPrefix(l, ".proactive"))
			if len(fields) != 2 && len(fields) != 3 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".proactive needs <start_ratio> <blocking_ratio> [min_yield], such as .proactive 0.75 0.90 0.10; got %q", strings.TrimSpace(strings.TrimPrefix(l, ".proactive")))}
			}
			startRatio, err1 := strconv.ParseFloat(fields[0], 64)
			blockRatio, err2 := strconv.ParseFloat(fields[1], 64)
			minYield := 0.10
			var err3 error
			if len(fields) == 3 {
				minYield, err3 = strconv.ParseFloat(fields[2], 64)
			}
			if err1 != nil || err2 != nil || err3 != nil ||
				math.IsNaN(startRatio) || math.IsInf(startRatio, 0) ||
				math.IsNaN(blockRatio) || math.IsInf(blockRatio, 0) ||
				math.IsNaN(minYield) || math.IsInf(minYield, 0) ||
				startRatio <= 0 || blockRatio <= startRatio || blockRatio > 1 ||
				minYield <= 0 || minYield >= 1 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".proactive needs 0 < start < blocking <= 1 and 0 < min_yield < 1, got %q", strings.TrimSpace(strings.TrimPrefix(l, ".proactive")))}
			}
			a.Proactive = true
			a.ProactiveStartRatio = startRatio
			a.ProactiveBlockingRatio = blockRatio
			a.ProactiveMinYield = minYield
		case hasDirective(b, ".workspace"):
			fields := strings.Fields(strings.TrimPrefix(l, ".workspace"))
			if len(fields) > 2 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".workspace takes an optional size and file count, such as .workspace 4MiB 256; got %q", strings.TrimSpace(strings.TrimPrefix(l, ".workspace")))}
			}
			a.Workspace = true
			if len(fields) > 0 {
				n, err := parseSize(fields[0])
				if err != nil {
					return nil, &Error{Offset: off, Msg: fmt.Sprintf(".workspace size must be a positive number of bytes, such as 4MiB or 512KiB; got %q", fields[0])}
				}
				a.WorkspaceBytes = n
			}
			if len(fields) > 1 {
				n, err := strconv.Atoi(fields[1])
				if err != nil || n < 1 {
					return nil, &Error{Offset: off, Msg: fmt.Sprintf(".workspace file count must be a positive integer, got %q", fields[1])}
				}
				a.WorkspaceFiles = n
			}
		case hasDirective(b, ".maxtasks"):
			v := strings.TrimSpace(strings.TrimPrefix(l, ".maxtasks"))
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".maxtasks needs a positive integer, got %q", v)}
			}
			a.MaxTasks = n
		case hasDirective(b, ".recover"):
			if rest := strings.TrimSpace(strings.TrimPrefix(l, ".recover")); rest != "" {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".recover takes no arguments, got %q", rest)}
			}
			a.Recover = true
		default:
			desc = append(desc, l)
		}
	}
	a.Description = strings.TrimRight(trimLeadingBlankLines(strings.Join(desc, "\n")), " \t\n")
	return a, nil
}

// parseComputer parses the arguments of a .computer line: none, or
// virtual with an optional size and file count.
func (a *Agent) parseComputer(fields []string, off int) error {
	if a.Computer {
		return &Error{Offset: off, Msg: "only one .computer line"}
	}
	a.Computer = true
	if len(fields) == 0 {
		return nil
	}
	if fields[0] != "virtual" {
		return &Error{Offset: off, Msg: fmt.Sprintf(".computer takes no argument (the host sets Computer) or virtual [size [files]], such as .computer virtual 16MiB 2048; got %q", strings.Join(fields, " "))}
	}
	if len(fields) > 3 {
		return &Error{Offset: off, Msg: fmt.Sprintf(".computer virtual takes an optional size and file count, such as .computer virtual 16MiB 2048; got %q", strings.Join(fields, " "))}
	}
	a.ComputerVirtual = true
	if len(fields) > 1 {
		n, err := parseSize(fields[1])
		if err != nil {
			return &Error{Offset: off, Msg: fmt.Sprintf(".computer virtual size must be a positive number of bytes, such as 16MiB or 512KiB; got %q", fields[1])}
		}
		a.ComputerBytes = n
	}
	if len(fields) > 2 {
		n, err := strconv.Atoi(fields[2])
		if err != nil || n < 1 {
			return &Error{Offset: off, Msg: fmt.Sprintf(".computer virtual file count must be a positive integer, got %q", fields[2])}
		}
		a.ComputerFiles = n
	}
	return nil
}

// parseSize reads a byte size: a positive integer with an optional KiB or
// MiB suffix (K, KB, M and MB mean the same).
func parseSize(v string) (int64, error) {
	mult := int64(1)
	upper := strings.ToUpper(v)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"KB", 1 << 10}, {"MB", 1 << 20}, {"K", 1 << 10}, {"M", 1 << 20}, {"B", 1}} {
		if strings.HasSuffix(upper, u.suffix) {
			upper, mult = strings.TrimSuffix(upper, u.suffix), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(upper, 10, 64)
	if err != nil || n < 1 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid size %q", v)
	}
	return n * mult, nil
}
