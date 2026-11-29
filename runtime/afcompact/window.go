package afcompact

import "encoding/json"

// Default context-window budgeting constants used when BudgetConfig fields are
// zero.
const (
	DefaultReservedOutputTokens  = 8192
	DefaultCompactThresholdRatio = 0.70
	DefaultSynthesisRatio        = 0.85
	DefaultBudgetSynthesisPrompt = "The conversation and tool history are approaching the model context limit. Do not call any more tools. Write your final answer now using the tool results and conversation context you already have."
)

// ModelLimits captures a model's context window and output reservation.
type ModelLimits struct {
	MaxInputTokens       int32
	MaxOutputTokens      int32
	MaxTotalTokens       int32
	ReservedOutputTokens int32
}

// HasContextWindow reports whether any input or total token window is set.
func (l ModelLimits) HasContextWindow() bool {
	return l.MaxInputTokens > 0 || l.MaxTotalTokens > 0
}

// ContextWindowTokens returns the model's total window (preferring
// MaxTotalTokens when set, falling back to MaxInputTokens).
func (l ModelLimits) ContextWindowTokens() int32 {
	if l.MaxTotalTokens > 0 {
		return l.MaxTotalTokens
	}
	return l.MaxInputTokens
}

// AvailableInputBudgetChars computes the usable input character budget and
// reserved output characters for l.
func (l ModelLimits) AvailableInputBudgetChars(charsPerToken, defaultReservedOutput int) (budget int, reservedOutputChars int) {
	if charsPerToken <= 0 {
		charsPerToken = CharsPerToken
	}
	if defaultReservedOutput <= 0 {
		defaultReservedOutput = DefaultReservedOutputTokens
	}
	contextWindowTokens := int(l.ContextWindowTokens())
	if contextWindowTokens <= 0 {
		return 0, 0
	}
	reservedTokens := defaultReservedOutput
	if l.ReservedOutputTokens > 0 {
		reservedTokens = int(l.ReservedOutputTokens)
	}
	if l.MaxOutputTokens > 0 {
		reservedTokens = min(reservedTokens, int(l.MaxOutputTokens))
	}
	// Never let output reservation consume the whole window (leaving zero input
	// budget for even tiny messages). Cap default reservations at window/4 and
	// explicit caller reservations at window/2.
	if l.ReservedOutputTokens > 0 {
		reservedTokens = min(reservedTokens, max(1, contextWindowTokens/2))
	} else {
		reservedTokens = min(reservedTokens, contextWindowTokens/4)
	}
	if reservedTokens <= 0 {
		reservedTokens = 1
	}
	availableTokens := contextWindowTokens - reservedTokens
	if l.MaxInputTokens > 0 {
		availableTokens = min(availableTokens, int(l.MaxInputTokens))
	}
	if availableTokens < 0 {
		availableTokens = 0
	}
	reservedOutputChars = reservedTokens * charsPerToken
	budget = availableTokens * charsPerToken
	return budget, reservedOutputChars
}

// ApplyRejectedContextLimit lowers limits to a provider-reported context window
// (never raising a configured limit). It returns true if limits changed.
func ApplyRejectedContextLimit(limits *ModelLimits, window int32, defaultReservedOutput int) bool {
	if limits == nil || window < 64 {
		return false
	}
	if current := limits.ContextWindowTokens(); current > 0 && current <= window {
		return false
	}
	if defaultReservedOutput <= 0 {
		defaultReservedOutput = DefaultReservedOutputTokens
	}
	limits.MaxTotalTokens = window
	if limits.MaxInputTokens == 0 || limits.MaxInputTokens > window {
		limits.MaxInputTokens = window
	}
	reserved := int(limits.ReservedOutputTokens)
	if reserved <= 0 {
		reserved = defaultReservedOutput
	}
	if limits.MaxOutputTokens > 0 {
		reserved = min(reserved, int(limits.MaxOutputTokens))
	}
	limits.ReservedOutputTokens = int32(min(reserved, int(window)/4))
	return true
}

// ObservedContext anchors budget estimation on the provider's most recent
// reported prompt_tokens plus characters appended since that call.
type ObservedContext struct {
	PromptTokens int64
	CharsSince   int
}

// EstimatedChars converts the observed prompt tokens plus CharsSince to
// estimated input characters.
func (o ObservedContext) EstimatedChars(charsPerToken int) int {
	if o.PromptTokens <= 0 {
		return 0
	}
	if charsPerToken <= 0 {
		charsPerToken = CharsPerToken
	}
	return int(o.PromptTokens)*charsPerToken + o.CharsSince
}

// BudgetAction describes how an agent loop should proceed before a provider
// turn.
type BudgetAction string

const (
	BudgetContinue       BudgetAction = "continue"
	BudgetCompact        BudgetAction = "compact"
	BudgetForceSynthesis BudgetAction = "force_synthesis"
	BudgetExceeded       BudgetAction = "exceeded"
)

// BudgetConfig tunes threshold ratios and prompt overhead for CheckBudget.
type BudgetConfig struct {
	CompactRatio          float64
	SynthesisRatio        float64
	CharsPerToken         int
	DefaultReservedOutput int
	SynthesisPrompt       string
	// SynthesisOverheadChars overrides the computed JSON user-message size of
	// SynthesisPrompt when positive.
	SynthesisOverheadChars int
}

// BudgetInput is the provider-agnostic input to CheckBudget.
type BudgetInput struct {
	Config          BudgetConfig
	Observed        ObservedContext
	Limits          ModelLimits
	HasTools        bool
	SynthesisForced bool
	MessageChars    int
	ToolSchemaChars int
}

// BudgetCheck captures a pre-turn context budget evaluation.
type BudgetCheck struct {
	Action              BudgetAction
	MessageChars        int
	ToolSchemaChars     int
	EstimatedInputChars int
	InputBudgetChars    int
	ReservedOutputChars int
	CompactTargetChars  int
	ToolsDisabled       bool
	ObservedTokensUsed  bool
}

// ContextBudgetError is returned when the loop stops because accumulated
// context exceeds the model window even after compaction.
type ContextBudgetError struct {
	Check BudgetCheck
	Turn  int
}

func (e *ContextBudgetError) Error() string {
	return "agent stopped: conversation and tool history are too large to continue"
}

// ClientMessage returns a safe user-facing explanation of the context limit.
func (e *ContextBudgetError) ClientMessage() string {
	return "The conversation is too large to continue safely. Try a model with a larger context window, or shorten the latest message or attachments."
}

func estimateSynthesisOverhead(prompt string) int {
	payload, err := json.Marshal(struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{Role: "user", Content: prompt})
	if err != nil {
		return len(prompt)
	}
	return len(payload)
}

// CheckBudget evaluates whether the next provider turn fits within Limits or
// needs compaction, forced synthesis, or an exceeded stop.
func CheckBudget(in BudgetInput) BudgetCheck {
	cfg := in.Config
	if cfg.CharsPerToken <= 0 {
		cfg.CharsPerToken = CharsPerToken
	}
	if cfg.DefaultReservedOutput <= 0 {
		cfg.DefaultReservedOutput = DefaultReservedOutputTokens
	}
	if cfg.CompactRatio <= 0 {
		cfg.CompactRatio = DefaultCompactThresholdRatio
	} else if cfg.CompactRatio > 1 {
		cfg.CompactRatio = 1
	}
	if cfg.SynthesisRatio <= 0 {
		cfg.SynthesisRatio = DefaultSynthesisRatio
	} else if cfg.SynthesisRatio > 1 {
		cfg.SynthesisRatio = 1
	}
	if cfg.SynthesisPrompt == "" {
		cfg.SynthesisPrompt = DefaultBudgetSynthesisPrompt
	}

	messageChars := in.MessageChars
	observedChars := in.Observed.EstimatedChars(cfg.CharsPerToken)
	observedMessageChars := max(0, observedChars-in.ToolSchemaChars)
	observedTokensUsed := observedChars > 0 && observedMessageChars >= messageChars
	if observedMessageChars > messageChars {
		messageChars = observedMessageChars
	}
	budget, reserved := in.Limits.AvailableInputBudgetChars(cfg.CharsPerToken, cfg.DefaultReservedOutput)

	check := BudgetCheck{
		MessageChars:        messageChars,
		ToolSchemaChars:     in.ToolSchemaChars,
		InputBudgetChars:    budget,
		ReservedOutputChars: reserved,
		EstimatedInputChars: messageChars + in.ToolSchemaChars,
		ObservedTokensUsed:  observedTokensUsed,
	}

	if budget == 0 {
		if in.Limits.HasContextWindow() {
			check.Action = BudgetExceeded
			check.ToolsDisabled = true
			return check
		}
		check.Action = BudgetContinue
		return check
	}

	synthesisOverhead := 0
	if in.HasTools && !in.SynthesisForced {
		if cfg.SynthesisOverheadChars > 0 {
			synthesisOverhead = cfg.SynthesisOverheadChars
		} else {
			synthesisOverhead = estimateSynthesisOverhead(cfg.SynthesisPrompt)
		}
	}

	totalWithTools := messageChars + in.ToolSchemaChars
	totalForSynthesis := messageChars + synthesisOverhead
	if in.SynthesisForced {
		totalForSynthesis += in.ToolSchemaChars
	}
	compactThreshold := int(float64(budget) * cfg.CompactRatio)
	check.CompactTargetChars = compactThreshold

	if totalForSynthesis > budget {
		check.Action = BudgetExceeded
		check.ToolsDisabled = true
		check.EstimatedInputChars = totalForSynthesis
		return check
	}

	threshold := int(float64(budget) * cfg.SynthesisRatio)
	if in.HasTools && !in.SynthesisForced && totalWithTools >= threshold {
		check.Action = BudgetForceSynthesis
		check.ToolsDisabled = true
		check.EstimatedInputChars = totalForSynthesis
		return check
	}
	if in.HasTools && !in.SynthesisForced && totalWithTools >= compactThreshold {
		check.Action = BudgetCompact
		return check
	}

	check.Action = BudgetContinue
	return check
}
