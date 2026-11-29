package afcompact

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// RunState tracks mutable context-window and compaction state across an agent
// run. Pass a pointer in ContextConfig.State to inspect compaction counts,
// remapped prefix markers, and the final budget check even when Run returns an
// error.
type RunState struct {
	Limits             ModelLimits
	BaseLen            int
	PrefixMarker       int
	LastPromptTokens   int64
	CharsSincePrompt   int
	ContextCompactions int
	SynthesisForced    bool
	EmergencyAttempted bool
	LastBudgetCheck    BudgetCheck
}

// ContextConfig configures generated context-window management (budgeting,
// mid-turn compaction, proactive async folding, and provider overflow recovery)
// for an afagent.Loop.
type ContextConfig struct {
	// Limits specifies the active model's context window. When zero and State
	// has no window, budgeting and proactive folding are no-ops.
	Limits ModelLimits
	// Budget configures CheckBudget ratios, output reservation, and synthesis prompt.
	Budget BudgetConfig
	// Proactive configures AsyncCompactor thresholds and chunk limits.
	Proactive AsyncConfig
	// Emergency configures lossy/deterministic emergency recovery.
	Emergency EmergencyConfig
	// KeepRounds is the number of recent tool rounds preserved by mid-turn compaction.
	KeepRounds int
	// EnableCompact enables mid-turn compaction under context pressure (before
	// SynthesisForced) so older current-turn tool rounds are cleared or folded
	// before falling back to forced synthesis or BudgetExceeded.
	EnableCompact bool
	// EnableBudget enables pre-turn context-window budgeting.
	EnableBudget bool
	// EnableProactive enables background proactive/blocking snapshot compaction.
	EnableProactive bool
	// EnableRecover enables one-shot emergency recovery on BudgetExceeded and
	// provider context-overflow errors.
	EnableRecover bool
	// Summarizer summarizes folded tool rounds or conversation snapshots.
	Summarizer TurnSummarizer
	// Adapter customizes message sizing, boundaries, and rendering for normal
	// compaction. When nil, MessageAdapter with KeepRounds is used.
	Adapter *Adapter[afagent.Message]
	// RecoveryAdapter customizes emergency recovery (for example retaining
	// immutable instructions + the latest user message). When nil, MessageAdapter
	// with RetainLatestUser: true is used.
	RecoveryAdapter *Adapter[afagent.Message]
	// State optionally exposes mutable compaction and budget counters across
	// the run, including on error returns.
	State *RunState
	// OnEvent receives compaction progress events.
	OnEvent func(TurnEvent)
	// SystemChars overrides len(loop.System) when estimating system prompt size.
	SystemChars int
	// EstimateToolSchemaChars overrides JSON-length tool schema sizing.
	EstimateToolSchemaChars func(tools []afagent.ToolSpec) int
	// OnBudgetCheck observes every pre-turn CheckBudget result.
	OnBudgetCheck func(turn int, check BudgetCheck)
	// IsOverflow classifies provider context-window rejections (wired to
	// afmodel.IsContextOverflow by generated .recover agents).
	IsOverflow func(error) bool
	// ParseContextLimit extracts a provider-reported token window from an error
	// (wired to afmodel.ParseContextLimit by generated .recover agents).
	ParseContextLimit func(error) (int32, bool)
	// IsUnstructuredOverflow detects bodyless HTTP 400 rejections on very large
	// requests (wired to afmodel.IsUnstructuredContextRejection by .recover).
	IsUnstructuredOverflow func(err error, requestChars int) bool
	// OnRecovered runs after emergency recovery adjusts limits or messages.
	OnRecovered func(turn int, limits ModelLimits, limitUpdated bool, elapsed time.Duration)
	// OnCompact runs after mid-turn compaction completes.
	OnCompact func(turn int, outcome TurnCompactionOutcome[afagent.Message], elapsed time.Duration)
	// OnProactiveFold runs after proactive async folding replaces messages.
	OnProactiveFold func(turn int, elapsed time.Duration)
}

// Controller manages context budgeting, mid-turn compaction, proactive async
// folding, and overflow recovery for a single afagent.Loop execution.
type Controller struct {
	cfg                 ContextConfig
	state               *RunState
	adapter             Adapter[afagent.Message]
	recoveryAdapter     Adapter[afagent.Message]
	async               AsyncCompactor[afagent.Message]
	lastObservedPrefix  []afagent.Message
	lastRequestChars    int
	lastEffectiveReq    afagent.Request
	hasLastEffectiveReq bool
	cachedTurn          int
	cachedTools         []afagent.ToolSpec
	baseLenInit         bool
	emergencyAttempted  bool
}

func retainWithLatestUser(
	messages []afagent.Message,
	base []afagent.Message,
	turnStart func(afagent.Message) bool,
	pinned func(int, afagent.Message) bool,
	marshalFn func(afagent.Message) (json.RawMessage, error),
) []afagent.Message {
	lastUser := -1
	for i, m := range messages {
		if turnStart(m) {
			lastUser = i
		}
	}
	if lastUser < 0 {
		return base
	}
	pinnedCount := 0
	if pinned != nil {
		for i, m := range messages {
			if pinned(i, m) {
				pinnedCount++
			}
		}
	}
	// If the custom Retain already kept a non-pinned user turn (for example a
	// rewritten or truncated copy of the latest request), do not append a
	// duplicate copy. Only apply this positional shortcut when there is a
	// non-empty pinned prefix; otherwise fall through to the exact-message check.
	if pinnedCount > 0 {
		for i, m := range base {
			if i >= pinnedCount && turnStart(m) {
				return base
			}
		}
	}
	marshalOne := marshalFn
	if marshalOne == nil {
		marshalOne = func(m afagent.Message) (json.RawMessage, error) {
			b, err := json.Marshal(m)
			return json.RawMessage(b), err
		}
	}
	target, err := marshalOne(messages[lastUser])
	if err != nil {
		return base
	}
	for _, m := range base {
		b, mErr := marshalOne(m)
		if mErr == nil && string(b) == string(target) {
			return base
		}
	}
	out := make([]afagent.Message, len(base)+1)
	copy(out, base)
	out[len(base)] = messages[lastUser]
	return out
}

// NewController constructs a Controller for cfg. Call Close when the run ends.
func NewController(cfg ContextConfig) *Controller {
	state := cfg.State
	if state == nil {
		state = &RunState{}
	}
	if !state.Limits.HasContextWindow() && cfg.Limits.HasContextWindow() {
		state.Limits = cfg.Limits
	}
	keepRounds := cfg.KeepRounds
	if keepRounds <= 0 {
		keepRounds = DefaultTurnKeepRounds
	}
	var adapter Adapter[afagent.Message]
	if cfg.Adapter != nil {
		adapter = *cfg.Adapter
	} else {
		adapter = MessageAdapter(MessageAdapterConfig{KeepRounds: keepRounds})
	}
	var recoveryAdapter Adapter[afagent.Message]
	if cfg.RecoveryAdapter != nil {
		recoveryAdapter = *cfg.RecoveryAdapter
	} else if cfg.Adapter != nil {
		recoveryAdapter = *cfg.Adapter
		if recoveryAdapter.Retain == nil {
			recoveryAdapter.Retain = MessageAdapter(MessageAdapterConfig{KeepRounds: keepRounds, RetainLatestUser: true}).Retain
		} else {
			baseRetain := recoveryAdapter.Retain
			turnStart := recoveryAdapter.TurnStart
			if turnStart == nil {
				turnStart = MessageAdapter(MessageAdapterConfig{KeepRounds: keepRounds, RetainLatestUser: true}).TurnStart
			}
			pinnedFn := recoveryAdapter.Pinned
			marshalFn := recoveryAdapter.MarshalMessage
			recoveryAdapter.Retain = func(m []afagent.Message) []afagent.Message {
				return retainWithLatestUser(m, baseRetain(m), turnStart, pinnedFn, marshalFn)
			}
		}
	} else {
		recoveryAdapter = MessageAdapter(MessageAdapterConfig{KeepRounds: keepRounds, RetainLatestUser: true})
	}
	if cfg.Emergency.IsContextRejection == nil && cfg.IsOverflow != nil {
		cfg.Emergency.IsContextRejection = cfg.IsOverflow
	}
	return &Controller{
		cfg:                cfg,
		state:              state,
		adapter:            adapter,
		recoveryAdapter:    recoveryAdapter,
		emergencyAttempted: state.EmergencyAttempted,
	}
}

// State returns the mutable RunState owned or shared by the controller.
func (c *Controller) State() *RunState {
	return c.state
}

// Close cancels any in-flight proactive compaction goroutine.
func (c *Controller) Close() {
	c.async.Close()
}

func (c *Controller) systemChars(loopSystem string) int {
	if c.cfg.SystemChars > 0 {
		return c.cfg.SystemChars
	}
	return len(loopSystem)
}

func (c *Controller) toolSchemaChars(tools []afagent.ToolSpec) int {
	if len(tools) == 0 {
		return 0
	}
	if c.cfg.EstimateToolSchemaChars != nil {
		return c.cfg.EstimateToolSchemaChars(tools)
	}
	b, err := json.Marshal(tools)
	if err != nil {
		return 0
	}
	return len(b)
}

func (c *Controller) messageChars(messages []afagent.Message, systemChars int) int {
	n := systemChars
	if c.adapter.Size != nil {
		n += c.adapter.Size(messages)
	}
	return n
}

func (c *Controller) resetObserved() {
	c.state.LastPromptTokens = 0
	c.state.CharsSincePrompt = 0
	c.lastObservedPrefix = nil
}

func messagesEqual(a, b afagent.Message) bool {
	if a.Role != b.Role || a.Content != b.Content || a.ToolCallID != b.ToolCallID || a.IsError != b.IsError || a.Source != b.Source {
		return false
	}
	if len(a.ToolCalls) != len(b.ToolCalls) || len(a.Parts) != len(b.Parts) {
		return false
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i].ID != b.ToolCalls[i].ID || a.ToolCalls[i].Name != b.ToolCalls[i].Name || a.ToolCalls[i].Arguments != b.ToolCalls[i].Arguments {
			return false
		}
	}
	for i := range a.Parts {
		pa, pb := a.Parts[i], b.Parts[i]
		if pa.Kind != pb.Kind || pa.Text != pb.Text || pa.URL != pb.URL || pa.MIMEType != pb.MIMEType || pa.Filename != pb.Filename || pa.EstimatedTokens != pb.EstimatedTokens || !bytes.Equal(pa.Data, pb.Data) {
			return false
		}
	}
	if (a.Native == nil) != (b.Native == nil) {
		return false
	}
	if a.Native != nil && (a.Native.Provider != b.Native.Provider || !bytes.Equal(a.Native.Data, b.Native.Data)) {
		return false
	}
	return true
}

func (c *Controller) prefixMatchesObserved(messages []afagent.Message) bool {
	if len(messages) < len(c.lastObservedPrefix) {
		return false
	}
	for i := range c.lastObservedPrefix {
		if !messagesEqual(messages[i], c.lastObservedPrefix[i]) {
			return false
		}
	}
	return true
}

func (c *Controller) checkBudget(messages []afagent.Message, systemChars int, tools []afagent.ToolSpec, omitTools bool) BudgetCheck {
	hasTools := len(tools) > 0 && !c.state.SynthesisForced
	schemaChars := 0
	if len(tools) > 0 && (!c.state.SynthesisForced || !omitTools) {
		schemaChars = c.toolSchemaChars(tools)
	}
	return CheckBudget(BudgetInput{
		Config: c.cfg.Budget,
		Observed: ObservedContext{
			PromptTokens: c.state.LastPromptTokens,
			CharsSince:   c.state.CharsSincePrompt,
		},
		Limits:          c.state.Limits,
		HasTools:        hasTools,
		SynthesisForced: c.state.SynthesisForced,
		MessageChars:    c.messageChars(messages, systemChars),
		ToolSchemaChars: schemaChars,
	})
}

func (c *Controller) recoverOnce(ctx context.Context, messages []afagent.Message, turn int, rejection error) ([]afagent.Message, bool) {
	started := time.Now()
	limitUpdated := false
	if rejection != nil && c.cfg.ParseContextLimit != nil {
		if window, ok := c.cfg.ParseContextLimit(rejection); ok {
			limitUpdated = ApplyRejectedContextLimit(&c.state.Limits, window, c.cfg.Budget.DefaultReservedOutput)
		}
	}
	// Clear any prior async fold mapping so deterministic emergency fallback
	// cannot replay a stale marker remap from an earlier proactive fold.
	c.async.AppliedEnd = 0
	c.async.AppliedPrefix = -1
	next, changed := RecoverContextOnce(ctx, &c.emergencyAttempted, &c.async, messages, turn, AsyncOptions[afagent.Message]{
		Compactor: c.cfg.Summarizer,
		Emit:      c.cfg.OnEvent,
		Adapter:   c.recoveryAdapter,
		Config:    c.cfg.Proactive,
	}, c.cfg.Emergency)
	c.state.EmergencyAttempted = c.emergencyAttempted
	if changed {
		if c.async.AppliedEnd > 0 {
			c.state.PrefixMarker = c.async.RemapMarker(c.state.PrefixMarker)
		} else {
			c.state.PrefixMarker = min(c.state.PrefixMarker, max(0, len(next)-1))
		}
		c.state.BaseLen = len(next)
		c.state.ContextCompactions++
		c.resetObserved()
		if c.cfg.OnRecovered != nil {
			c.cfg.OnRecovered(turn, c.state.Limits, limitUpdated, time.Since(started))
		}
		return next, true
	}
	if limitUpdated && c.cfg.OnRecovered != nil {
		c.cfg.OnRecovered(turn, c.state.Limits, true, time.Since(started))
	}
	return messages, false
}

// WrapLoop installs context-window budgeting, mid-turn/proactive compaction,
// and overflow recovery hooks onto loop, chaining any hooks already set on it.
func (c *Controller) WrapLoop(loop *afagent.Loop) {
	if loop == nil {
		return
	}
	origBeforeTurn := loop.BeforeTurn
	origToolsForTurn := loop.ToolsForTurn
	origModel := loop.Model
	origRecover := loop.RecoverModelError
	baseTools := loop.Tools
	loopSystem := loop.System
	omitTools := loop.OmitToolsWhenNoToolCalls
	needsBudget := c.cfg.EnableBudget || c.cfg.EnableCompact || c.cfg.EnableProactive

	resolveTools := func(ctx context.Context, turn int, msgs []afagent.Message) ([]afagent.ToolSpec, error) {
		if origToolsForTurn == nil {
			return baseTools, nil
		}
		resolved, err := origToolsForTurn(ctx, turn, msgs)
		if err != nil {
			return nil, err
		}
		c.cachedTurn = turn
		c.cachedTools = resolved
		return resolved, nil
	}

	loop.BeforeTurn = func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error) {
		if origBeforeTurn != nil {
			var err error
			messages, err = origBeforeTurn(ctx, turn, messages)
			if err != nil {
				return messages, err
			}
		}
		if !c.baseLenInit {
			c.state.BaseLen = len(messages)
			c.baseLenInit = true
		} else if c.state.BaseLen > len(messages) {
			c.state.BaseLen = len(messages)
		}

		if len(c.lastObservedPrefix) > 0 {
			if c.prefixMatchesObserved(messages) && c.adapter.Size != nil {
				c.state.CharsSincePrompt = c.adapter.Size(messages[len(c.lastObservedPrefix):])
			} else {
				c.resetObserved()
			}
		}

		turnTools, err := resolveTools(ctx, turn, messages)
		if err != nil {
			return messages, err
		}

		sysChars := c.systemChars(loopSystem)
		c.lastRequestChars = c.messageChars(messages, sysChars)
		if len(turnTools) > 0 && (!c.state.SynthesisForced || !omitTools) {
			c.lastRequestChars += c.toolSchemaChars(turnTools)
		}

		if !needsBudget || !c.state.Limits.HasContextWindow() {
			return messages, nil
		}

		check := c.checkBudget(messages, sysChars, turnTools, omitTools)

		blockingRatio := c.cfg.Proactive.withDefaults().BlockingRatio
		blockingThreshold := int(float64(check.InputBudgetChars) * blockingRatio)

		// Proactive background/blocking snapshot compaction.
		if c.cfg.EnableProactive && c.cfg.Summarizer != nil && check.InputBudgetChars > 0 {
			started := time.Now()
			next, changed, stepErr := c.async.Step(ctx, messages, check, turn, AsyncOptions[afagent.Message]{
				Compactor: c.cfg.Summarizer,
				Emit:      c.cfg.OnEvent,
				Adapter:   c.adapter,
				Config:    c.cfg.Proactive,
			})
			if stepErr != nil && ctx.Err() != nil {
				return messages, stepErr
			}
			if changed && stepErr == nil {
				messages = next
				c.state.PrefixMarker = c.async.RemapMarker(c.state.PrefixMarker)
				c.state.BaseLen = c.async.RemapMarker(c.state.BaseLen)
				c.state.ContextCompactions++
				c.resetObserved()
				if c.cfg.OnProactiveFold != nil {
					c.cfg.OnProactiveFold(turn, time.Since(started))
				}
				if turnTools, err = resolveTools(ctx, turn, messages); err != nil {
					return messages, err
				}
				check = c.checkBudget(messages, sysChars, turnTools, omitTools)
				blockingThreshold = int(float64(check.InputBudgetChars) * blockingRatio)
			}
			// Keep working with tools while a background snapshot fold is
			// distilling, as long as the full with-tools prompt fits within
			// both the input budget and the blocking watermark and synthesis
			// was not already forced (even if synthesisOverhead alone would
			// report BudgetExceeded for a hypothetical synthesis turn).
			withTools := check.MessageChars + check.ToolSchemaChars
			if !c.state.SynthesisForced && c.async.Pending() && withTools < blockingThreshold && withTools <= check.InputBudgetChars {
				check.Action = BudgetContinue
				check.ToolsDisabled = false
				check.EstimatedInputChars = withTools
			}
		}

		// Mid-turn compaction of current-turn tool rounds under context
		// pressure: try compacting older tool rounds before falling through to
		// forced synthesis or BudgetExceeded. When proactive snapshot folding
		// is active with a summarizer, defer mid-turn compaction until the
		// blocking watermark (where check.Action may already be
		// BudgetForceSynthesis or BudgetExceeded) so the prompt prefix stays
		// cache-stable while proactive folding handles the 75%-90% band.
		withToolsChars := check.MessageChars + check.ToolSchemaChars
		if c.cfg.EnableCompact && check.Action != BudgetContinue && !c.state.SynthesisForced && !c.async.Pending() &&
			(!c.cfg.EnableProactive || c.cfg.Summarizer == nil || withToolsChars >= blockingThreshold) {
			started := time.Now()
			keepRounds := c.cfg.KeepRounds
			if keepRounds <= 0 {
				keepRounds = DefaultTurnKeepRounds
			}
			outcome := RunTurnCompaction(ctx, TurnCompactionInput[afagent.Message]{
				Messages:    messages,
				BaseLen:     c.state.BaseLen,
				TargetChars: check.CompactTargetChars,
				KeepRounds:  keepRounds,
				Turn:        turn,
				Compactor:   c.cfg.Summarizer,
				Emit:        c.cfg.OnEvent,
				Adapter:     c.adapter,
			})
			if outcome.Changed {
				messages = outcome.Messages
				c.state.ContextCompactions++
				c.resetObserved()
				if c.cfg.OnCompact != nil {
					c.cfg.OnCompact(turn, outcome, time.Since(started))
				}
				if turnTools, err = resolveTools(ctx, turn, messages); err != nil {
					return messages, err
				}
				check = c.checkBudget(messages, sysChars, turnTools, omitTools)
			}
		}

		// Emergency one-shot recovery when budget is already exceeded.
		if check.Action == BudgetExceeded && c.cfg.EnableRecover && c.cfg.Summarizer != nil {
			if recovered, ok := c.recoverOnce(ctx, messages, turn, nil); ok {
				messages = recovered
				if turnTools, err = resolveTools(ctx, turn, messages); err != nil {
					return messages, err
				}
				check = c.checkBudget(messages, sysChars, turnTools, omitTools)
			}
		}

		if check.Action == BudgetForceSynthesis && !c.state.SynthesisForced {
			c.state.SynthesisForced = true
			prompt := c.cfg.Budget.SynthesisPrompt
			if prompt == "" {
				prompt = DefaultBudgetSynthesisPrompt
			}
			messages = append(messages, afagent.Message{
				Role:    afagent.User,
				Content: prompt,
				Source:  afagent.SourceLoop,
			})
			if turnTools, err = resolveTools(ctx, turn, messages); err != nil {
				return messages, err
			}
			// When tools remain attached on forced-synthesis turns, re-check the
			// final synthesis request with retained tool schemas included.
			if !omitTools && len(turnTools) > 0 {
				recheck := c.checkBudget(messages, sysChars, turnTools, omitTools)
				if recheck.Action == BudgetExceeded && c.cfg.EnableRecover && c.cfg.Summarizer != nil {
					if recovered, ok := c.recoverOnce(ctx, messages, turn, nil); ok {
						messages = recovered
						if turnTools, err = resolveTools(ctx, turn, messages); err != nil {
							return messages, err
						}
						recheck = c.checkBudget(messages, sysChars, turnTools, omitTools)
					}
				}
				if recheck.Action == BudgetExceeded {
					check = recheck
				}
			}
		}

		c.state.LastBudgetCheck = check
		if c.cfg.OnBudgetCheck != nil {
			c.cfg.OnBudgetCheck(turn, check)
		}

		if check.Action == BudgetExceeded {
			return messages, &ContextBudgetError{Check: check, Turn: turn}
		}

		c.lastRequestChars = c.messageChars(messages, sysChars)
		if len(turnTools) > 0 && (!c.state.SynthesisForced || !omitTools) {
			c.lastRequestChars += c.toolSchemaChars(turnTools)
		}
		return messages, nil
	}

	// Only wrap ToolsForTurn when the caller already supplied one, so a
	// toolless loop does not falsely report hasTools == true.
	if origToolsForTurn != nil {
		loop.ToolsForTurn = func(ctx context.Context, turn int, messages []afagent.Message) ([]afagent.ToolSpec, error) {
			if c.cachedTurn == turn {
				return c.cachedTools, nil
			}
			return origToolsForTurn(ctx, turn, messages)
		}
	}

	if origModel != nil {
		loop.Model = afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
			if c.state.SynthesisForced {
				req.NoToolCalls = true
				if omitTools {
					req.Tools = nil
				}
			}
			c.lastEffectiveReq = req
			c.hasLastEffectiveReq = true
			c.lastRequestChars = c.messageChars(req.Messages, c.systemChars(req.System)) + c.toolSchemaChars(req.Tools)
			resp, err := origModel.Complete(ctx, req)
			if err == nil && resp.Usage.InputTokens > 0 {
				c.state.LastPromptTokens = int64(resp.Usage.InputTokens)
				c.state.CharsSincePrompt = 0
				c.lastObservedPrefix = slices.Clone(req.Messages)
			}
			return resp, err
		})
	}

	if c.cfg.EnableRecover {
		loop.RecoverModelError = func(ctx context.Context, turn int, req afagent.Request, resp afagent.Response, err error) (afagent.ModelRecovery, error) {
			effectiveReq := req
			if c.hasLastEffectiveReq {
				effectiveReq = c.lastEffectiveReq
			}
			isOverflow := c.cfg.IsOverflow != nil && c.cfg.IsOverflow(err)
			if !isOverflow && c.cfg.IsUnstructuredOverflow != nil {
				isOverflow = c.cfg.IsUnstructuredOverflow(err, c.lastRequestChars)
			}
			if isOverflow && c.cfg.Summarizer != nil {
				if recovered, ok := c.recoverOnce(ctx, effectiveReq.Messages, turn, err); ok {
					return afagent.ModelRecovery{
						Retry:    true,
						Messages: recovered,
					}, nil
				}
			}
			if origRecover != nil {
				return origRecover(ctx, turn, effectiveReq, resp, err)
			}
			return afagent.ModelRecovery{}, nil
		}
	}
}
