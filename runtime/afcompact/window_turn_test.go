package afcompact

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
)

func TestCheckBudgetAndApplyRejectedLimit(t *testing.T) {
	limits := ModelLimits{MaxInputTokens: 1000, MaxOutputTokens: 200}
	// Available = (1000 - 200) * 4 = 3200 chars; compact at 70% = 2240, synth at 85% = 2720.
	c := CheckBudget(BudgetInput{
		Limits:       limits,
		MessageChars: 1000,
		HasTools:     true,
	})
	if c.Action != BudgetContinue || c.InputBudgetChars != 3200 {
		t.Fatalf("continue check = %+v", c)
	}
	c = CheckBudget(BudgetInput{
		Limits:       limits,
		MessageChars: 2300,
		HasTools:     true,
	})
	if c.Action != BudgetCompact || c.ToolsDisabled {
		t.Fatalf("compact check = %+v", c)
	}
	c = CheckBudget(BudgetInput{
		Limits:       limits,
		MessageChars: 2800,
		HasTools:     true,
	})
	if c.Action != BudgetForceSynthesis || !c.ToolsDisabled {
		t.Fatalf("force synthesis check = %+v", c)
	}
	c = CheckBudget(BudgetInput{
		Limits:       limits,
		MessageChars: 3300,
		HasTools:     true,
	})
	if c.Action != BudgetExceeded || !c.ToolsDisabled {
		t.Fatalf("exceeded check = %+v", c)
	}
	// Observed tokens override underestimate.
	c = CheckBudget(BudgetInput{
		Limits:       limits,
		MessageChars: 500,
		Observed:     ObservedContext{PromptTokens: 700, CharsSince: 100},
		HasTools:     true,
	})
	if !c.ObservedTokensUsed || c.Action != BudgetForceSynthesis {
		t.Fatalf("observed check = %+v", c)
	}

	// ApplyRejectedContextLimit only lowers limits.
	if !ApplyRejectedContextLimit(&limits, 500, DefaultReservedOutputTokens) {
		t.Fatal("expected limit to lower")
	}
	if limits.MaxTotalTokens != 500 || limits.MaxInputTokens != 500 || limits.ReservedOutputTokens != 125 {
		t.Fatalf("lowered limits = %+v", limits)
	}
	if ApplyRejectedContextLimit(&limits, 800, DefaultReservedOutputTokens) {
		t.Fatal("must not raise configured limit")
	}
}

type fakeTurnSummarizer struct {
	fn func(ctx context.Context, transcript string) (string, error)
}

func (f fakeTurnSummarizer) SummarizeTurn(ctx context.Context, transcript string) (string, error) {
	return f.fn(ctx, transcript)
}

func TestRunTurnCompactionAndAsyncAndRecovery(t *testing.T) {
	bigTool := strings.Repeat("x", 1200)
	msgs := []afagent.Message{
		{Role: afagent.User, Content: "task"},
		{Role: afagent.Assistant, Content: strings.Repeat("analysis ", 40), ToolCalls: []afagent.ToolCall{{ID: "1", Name: "read", Arguments: `{}`}}},
		{Role: afagent.Tool, ToolCallID: "1", Content: bigTool},
		{Role: afagent.Assistant, Content: strings.Repeat("more analysis ", 40), ToolCalls: []afagent.ToolCall{{ID: "2", Name: "read", Arguments: `{}`}}},
		{Role: afagent.Tool, ToolCallID: "2", Content: bigTool},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "3", Name: "read", Arguments: `{}`}}},
		{Role: afagent.Tool, ToolCallID: "3", Content: "recent-1"},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "4", Name: "read", Arguments: `{}`}}},
		{Role: afagent.Tool, ToolCallID: "4", Content: "recent-2"},
	}
	ad := MessageAdapter(MessageAdapterConfig{KeepRounds: 2, KeepChars: 100})
	var events []TurnEvent
	outcome := RunTurnCompaction(t.Context(), TurnCompactionInput[afagent.Message]{
		Compactor:   fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) { return "folded summary", nil }},
		Emit:        func(ev TurnEvent) { events = append(events, ev) },
		Adapter:     ad,
		Messages:    msgs,
		BaseLen:     1,
		TargetChars: 10, // force stage 2 fold
		Turn:        3,
		KeepRounds:  2,
	})
	if !outcome.Changed || len(outcome.Stages) != 2 || outcome.Stages[0] != StageMicrocompact || outcome.Stages[1] != StageFold {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(outcome.Messages) != 6 || !strings.Contains(outcome.Messages[1].Content, "folded summary") {
		t.Fatalf("folded messages = %+v", outcome.Messages)
	}
	if len(events) != 4 {
		t.Fatalf("events = %+v", events)
	}

	// Deterministic reduction drops oldest whole turns when microcompact isn't enough.
	longHistory := []afagent.Message{
		{Role: afagent.User, Content: "turn 1 " + strings.Repeat("a", 500)},
		{Role: afagent.Assistant, Content: "reply 1 " + strings.Repeat("b", 500)},
		{Role: afagent.User, Content: "turn 2 latest"},
	}
	reduced, info, ok := ReduceDeterministically(longHistory, 600, ad, nil)
	if !ok || !info.FitsTarget || !info.Reduced || info.Omitted != 2 || len(reduced) != 2 || !strings.Contains(reduced[0].Content, "Earlier conversation omitted") {
		t.Fatalf("reduced = %+v info = %+v ok = %v", reduced, info, ok)
	}
	// When reduction shrinks the prompt but still cannot reach targetChars, ok is false while info.Reduced is true.
	_, partialInfo, partialOK := ReduceDeterministically(longHistory, 300, ad, nil)
	if partialOK || !partialInfo.Reduced || partialInfo.FitsTarget {
		t.Fatalf("partial reduction = %+v ok = %v", partialInfo, partialOK)
	}

	// Emergency recovery falls back to deterministic recovery when helper fails.
	recoveryAd := MessageAdapter(MessageAdapterConfig{KeepRounds: 2, RetainLatestUser: true})
	var state AsyncCompactor[afagent.Message]
	attempted := false
	recovered, changed := RecoverContextOnce(
		t.Context(),
		&attempted,
		&state,
		longHistory,
		1,
		AsyncOptions[afagent.Message]{
			Compactor: fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) {
				return "", errors.New("helper unavailable")
			}},
			Adapter: recoveryAd,
		},
		EmergencyConfig{},
	)
	if !changed || len(recovered) != 2 || recovered[0].Content != "turn 2 latest" || !strings.Contains(recovered[1].Content, "Lossy emergency compaction") {
		t.Fatalf("recovered = %+v changed = %v", recovered, changed)
	}

	// RemapMarker edge cases: zero state, retained prefix, folded span, suffix.
	var zero AsyncCompactor[afagent.Message]
	if got := zero.RemapMarker(3); got != 3 {
		t.Fatalf("zero RemapMarker(3) = %d, want 3", got)
	}
	zero.AppliedEnd, zero.AppliedPrefix = 8, 2
	for in, want := range map[int]int{0: 0, 1: 1, 2: 2, 4: 2, 8: 3, 11: 6} {
		if got := zero.RemapMarker(in); got != want {
			t.Fatalf("RemapMarker(%d) = %d, want %d", in, got, want)
		}
	}

	// Budget ratio clamping and no-tool turn without synthesis overhead.
	exact := CheckBudget(BudgetInput{
		Limits:       ModelLimits{MaxInputTokens: 1000, MaxOutputTokens: 200},
		MessageChars: 3200,
		HasTools:     false,
		Config:       BudgetConfig{CompactRatio: 70, SynthesisRatio: 85},
	})
	if exact.Action != BudgetContinue {
		t.Fatalf("no-tool exact-fit turn should continue, got %+v", exact)
	}
	overWithTools := CheckBudget(BudgetInput{
		Limits:          ModelLimits{MaxInputTokens: 1000, MaxOutputTokens: 200},
		MessageChars:    2500,
		ToolSchemaChars: 800,
		HasTools:        true,
		Config:          BudgetConfig{CompactRatio: 70, SynthesisRatio: 85},
	})
	if overWithTools.Action != BudgetForceSynthesis {
		t.Fatalf("clamped ratios must force synthesis at budget boundary, got %+v", overWithTools)
	}

	// Empty candidates in SummarizeEmergency must return an error, not ("", nil).
	_, emptyCandErr := SummarizeEmergency(
		t.Context(),
		fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) {
			return "", errors.New("context_length_exceeded")
		}},
		"small",
		nil,
		EmergencyConfig{IsContextRejection: func(error) bool { return true }},
	)
	if emptyCandErr == nil {
		t.Fatal("expected error when emergency candidates are empty")
	}

	// ClearedToolResult must never expand and must be idempotent.
	borderline := strings.Repeat("a", 462)
	if got, ok := ClearedToolResult(borderline, 400); ok || got != borderline {
		t.Fatalf("borderline 462-rune output must not expand: ok=%v len=%d", ok, len([]rune(got)))
	}
	cleared, ok := ClearedToolResult(strings.Repeat("b", 1000), 400)
	if !ok {
		t.Fatal("expected 1000-rune output to clear")
	}
	if second, ok2 := ClearedToolResult(cleared, 400); ok2 || second != cleared {
		t.Fatalf("already-cleared output must stay stable: ok=%v", ok2)
	}

	// FoldableEnd must not panic for non-positive keepRounds.
	segs := []Segment{{Start: 0, End: 2}, {Start: 2, End: 4}, {Start: 4, End: 6}}
	if got := FoldableEnd(segs, 0, 0); got != 2 {
		t.Fatalf("FoldableEnd(..., 0) = %d, want 2", got)
	}

	// CompactTargetChars must equal compactThreshold without subtracting reserved twice.
	cTarget := CheckBudget(BudgetInput{
		Limits:       ModelLimits{MaxInputTokens: 1000, MaxOutputTokens: 200},
		MessageChars: 2300,
		HasTools:     true,
	})
	if cTarget.CompactTargetChars != 2240 {
		t.Fatalf("CompactTargetChars = %d, want 2240", cTarget.CompactTargetChars)
	}

	// Nil Adapter.Size must still allow folding when Compactor is present.
	nilSizeAd := MessageAdapter(MessageAdapterConfig{KeepRounds: 2, KeepChars: 100})
	nilSizeAd.Size = nil
	foldCalls := 0
	nilSizeOut := RunTurnCompaction(t.Context(), TurnCompactionInput[afagent.Message]{
		Compactor: fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) {
			foldCalls++
			return "folded with nil size", nil
		}},
		Adapter:     nilSizeAd,
		Messages:    msgs,
		BaseLen:     1,
		TargetChars: 1000,
		Turn:        2,
		KeepRounds:  2,
	})
	if foldCalls != 1 || !nilSizeOut.Changed {
		t.Fatalf("expected fold with nil Size: foldCalls=%d outcome=%+v", foldCalls, nilSizeOut)
	}

	// RemapMarker must preserve non-contiguous retained user message index.
	var remapState AsyncCompactor[afagent.Message]
	remapMsgs := []afagent.Message{
		{Role: afagent.User, Content: "pinned system context"},
		{Role: afagent.User, Content: strings.Repeat("old-a ", 200)},
		{Role: afagent.Assistant, Content: strings.Repeat("old-b ", 200)},
		{Role: afagent.User, Content: "latest retained user"},
		{Role: afagent.Assistant, Content: "recent reply"},
	}
	remapAd := MessageAdapter(MessageAdapterConfig{ProtectedPrefix: 1, KeepRounds: 1, RetainLatestUser: true})
	remapAd.Boundary = func(m []afagent.Message) int { return 4 }
	_, remapChanged, remapErr := remapState.Step(t.Context(), remapMsgs, BudgetCheck{InputBudgetChars: 100, EstimatedInputChars: 100}, 1, AsyncOptions[afagent.Message]{
		Compactor: fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) { return "short", nil }},
		Adapter:   remapAd,
		Config:    AsyncConfig{BlockingRatio: 1.0, ProactiveRatio: 1.0},
	})
	if remapErr != nil || !remapChanged {
		t.Fatalf("remap Step failed: changed=%v err=%v", remapChanged, remapErr)
	}
	// Original index 0 -> 0 (prefix), index 3 -> 1 (retained latest user), omitted index 1 -> 2 (summary note), index 4 -> 3 (tail).
	if got := remapState.RemapMarker(3); got != 1 {
		t.Fatalf("RemapMarker(3) = %d, want 1", got)
	}
	if got := remapState.RemapMarker(1); got != 2 {
		t.Fatalf("RemapMarker(1) = %d, want 2", got)
	}
	if got := remapState.RemapMarker(4); got != 3 {
		t.Fatalf("RemapMarker(4) = %d, want 3", got)
	}

	// EmergencyCandidates counts runes consistently for multibyte CJK input (matching ASCII parity).
	cjkMsgs := []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("漢", 800)},
		{Role: afagent.Assistant, Content: strings.Repeat("字", 800)},
		{Role: afagent.User, Content: "question"},
	}
	asciiMsgs := []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("a", 800)},
		{Role: afagent.Assistant, Content: strings.Repeat("b", 800)},
		{Role: afagent.User, Content: "question"},
	}
	cjkAd := MessageAdapter(MessageAdapterConfig{KeepRounds: 1, RetainLatestUser: true})
	cjkCands := EmergencyCandidates(cjkMsgs, cjkAd, EmergencyConfig{LossyMaxChars: 1200})
	asciiCands := EmergencyCandidates(asciiMsgs, cjkAd, EmergencyConfig{LossyMaxChars: 1200})
	if len(cjkCands) == 0 || len(cjkCands) != len(asciiCands) {
		t.Fatalf("expected CJK emergency candidates to match ASCII by rune count: cjk=%d ascii=%d", len(cjkCands), len(asciiCands))
	}

	// SynthesisForced=true must not re-trigger BudgetForceSynthesis even when HasTools=true.
	forcedCheck := CheckBudget(BudgetInput{
		Limits:          ModelLimits{MaxInputTokens: 1000, MaxOutputTokens: 200},
		MessageChars:    2800,
		HasTools:        true,
		SynthesisForced: true,
	})
	if forcedCheck.Action != BudgetContinue {
		t.Fatalf("SynthesisForced=true should continue within budget, got %+v", forcedCheck)
	}

	// Blocking without a compactor dispatches deterministic reduction.
	var noCompState AsyncCompactor[afagent.Message]
	reducedNoComp, changedNoComp, errNoComp := noCompState.Step(t.Context(), longHistory, BudgetCheck{InputBudgetChars: 500, EstimatedInputChars: 500}, 1, AsyncOptions[afagent.Message]{
		Adapter: ad,
	})
	if errNoComp != nil || !changedNoComp || len(reducedNoComp) >= len(longHistory) {
		t.Fatalf("blocking without compactor: changed=%v err=%v len=%d", changedNoComp, errNoComp, len(reducedNoComp))
	}

	// Fast synchronous blocking fold must never race with its own goroutine's deferred cancel.
	for i := range 25 {
		var fastState AsyncCompactor[afagent.Message]
		fastAttempted := false
		_, ok := RecoverContextOnce(
			t.Context(),
			&fastAttempted,
			&fastState,
			longHistory,
			1,
			AsyncOptions[afagent.Message]{
				Compactor: fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) {
					return "short summary", nil
				}},
				Adapter: recoveryAd,
			},
			EmergencyConfig{},
		)
		if !ok {
			t.Fatalf("iteration %d: fast blocking fold raced and failed", i)
		}
	}

	// Stalled summarizer exceeding FoldTimeout must fall back to deterministic emergency recovery.
	var timeoutState AsyncCompactor[afagent.Message]
	timeoutAttempted := false
	release := make(chan struct{})
	defer close(release)
	timeoutRecovered, timeoutOK := RecoverContextOnce(
		t.Context(),
		&timeoutAttempted,
		&timeoutState,
		longHistory,
		1,
		AsyncOptions[afagent.Message]{
			Compactor: fakeTurnSummarizer{fn: func(_ context.Context, _ string) (string, error) {
				<-release
				return "too late", nil
			}},
			Adapter: recoveryAd,
			Config:  AsyncConfig{FoldTimeout: 20 * time.Millisecond},
		},
		EmergencyConfig{},
	)
	if !timeoutOK || len(timeoutRecovered) != 2 || !strings.Contains(timeoutRecovered[1].Content, "Lossy emergency compaction") {
		t.Fatalf("fold timeout fallback = %+v ok=%v", timeoutRecovered, timeoutOK)
	}
}
