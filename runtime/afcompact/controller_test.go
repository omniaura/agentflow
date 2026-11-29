package afcompact_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
	"github.com/omniaura/agentflow/runtime/afcompact"
	"github.com/omniaura/agentflow/runtime/afmodel"
)

type stubSummarizer struct {
	summary string
	calls   int
}

func (s *stubSummarizer) SummarizeTurn(_ context.Context, _ string) (string, error) {
	s.calls++
	if s.summary == "" {
		return "compact summary", nil
	}
	return s.summary, nil
}

func TestControllerForcesSynthesisWhenNearBudget(t *testing.T) {
	state := &afcompact.RunState{}
	var seenRequests []afagent.Request

	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			seenRequests = append(seenRequests, req)
			return afagent.Response{
				Message: afagent.Message{Role: afagent.Assistant, Content: "final answer"},
			}, nil
		}),
		Tools: []afagent.ToolSpec{
			{Name: "search", Description: "search", Schema: []byte(`{"type":"object"}`)},
		},
		OmitToolsWhenNoToolCalls: true,
		Dispatch: func(_ context.Context, _ afagent.ToolCall) (string, error) {
			return "ok", nil
		},
	}

	// Window 1000 tokens -> 750 available = 3000 chars budget.
	// 85% synthesis threshold = 2550 chars. Send a 2600-char user message.
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Limits:       afcompact.ModelLimits{MaxTotalTokens: 1000},
		EnableBudget: true,
		Budget: afcompact.BudgetConfig{
			CompactRatio:    0.70,
			SynthesisRatio:  0.85,
			SynthesisPrompt: "STOP TOOLS AND ANSWER",
		},
		State: state,
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	res, err := loop.Run(context.Background(), []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("x", 2600)},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Final != "final answer" {
		t.Fatalf("Final = %q", res.Final)
	}
	if !state.SynthesisForced {
		t.Fatalf("expected SynthesisForced=true")
	}
	if len(seenRequests) != 1 {
		t.Fatalf("expected 1 model request, got %d", len(seenRequests))
	}
	if !seenRequests[0].NoToolCalls || len(seenRequests[0].Tools) != 0 {
		t.Fatalf("expected tools omitted on synthesis turn, got NoToolCalls=%v tools=%d", seenRequests[0].NoToolCalls, len(seenRequests[0].Tools))
	}
	lastMsg := seenRequests[0].Messages[len(seenRequests[0].Messages)-1]
	if lastMsg.Content != "STOP TOOLS AND ANSWER" || lastMsg.Source != afagent.SourceLoop {
		t.Fatalf("unexpected synthesis prompt message: %+v", lastMsg)
	}
}

func TestControllerRecoversOnProviderOverflow(t *testing.T) {
	state := &afcompact.RunState{
		Limits: afcompact.ModelLimits{MaxTotalTokens: 128000},
	}
	sum := &stubSummarizer{summary: "recovered short summary"}
	var recoveredCalls int
	var recoveredWindow int32
	calls := 0

	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{}, &afagent.ModelError{
					Status: 400,
					Err:    errors.New("This model's maximum context length is 4096 tokens."),
				}
			}
			return afagent.Response{
				Message: afagent.Message{Role: afagent.Assistant, Content: "recovered answer"},
			}, nil
		}),
	}

	ctrl := afcompact.NewController(afcompact.ContextConfig{
		EnableBudget:      true,
		EnableRecover:     true,
		Summarizer:        sum,
		State:             state,
		IsOverflow:        afmodel.IsContextOverflow,
		ParseContextLimit: afmodel.ParseContextLimit,
		OnRecovered: func(_ int, limits afcompact.ModelLimits, limitUpdated bool, _ time.Duration) {
			recoveredCalls++
			if limitUpdated {
				recoveredWindow = limits.ContextWindowTokens()
			}
		},
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	msgs := []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("old context ", 400)},
		{Role: afagent.Assistant, Content: strings.Repeat("old reply ", 400)},
		{Role: afagent.User, Content: "latest question"},
	}
	res, err := loop.Run(context.Background(), msgs)
	if err != nil {
		t.Fatalf("expected recovery, got err: %v", err)
	}
	if res.Final != "recovered answer" {
		t.Fatalf("Final = %q", res.Final)
	}
	if calls != 2 {
		t.Fatalf("expected 2 model calls (1 overflow + 1 retry), got %d", calls)
	}
	if recoveredCalls != 1 || recoveredWindow != 4096 {
		t.Fatalf("recoveredCalls=%d recoveredWindow=%d", recoveredCalls, recoveredWindow)
	}
	if state.ContextCompactions != 1 || !state.EmergencyAttempted {
		t.Fatalf("unexpected state: %+v", state)
	}
}

func TestControllerReturnsContextBudgetErrorWhenExceedsEvenAfterRecovery(t *testing.T) {
	state := &afcompact.RunState{}
	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			t.Fatal("model should not be called when budget is exceeded")
			return afagent.Response{}, nil
		}),
	}

	// Tiny 100-token window -> 75 available = 300 chars; no summarizer so recovery cannot shrink it.
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Limits:        afcompact.ModelLimits{MaxTotalTokens: 100},
		EnableBudget:  true,
		EnableRecover: true,
		State:         state,
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	_, err := loop.Run(context.Background(), []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("z", 1000)},
	})
	var budgetErr *afcompact.ContextBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("expected *afcompact.ContextBudgetError, got %v", err)
	}
	if state.LastBudgetCheck.Action != afcompact.BudgetExceeded {
		t.Fatalf("LastBudgetCheck.Action = %q", state.LastBudgetCheck.Action)
	}
}

func TestWatchdogFuncUsesDynamicFirstChunkTimeout(t *testing.T) {
	m := afmodel.WatchdogFunc(
		afagent.ModelFunc(func(ctx context.Context, _ afagent.Request) (afagent.Response, error) {
			<-ctx.Done()
			return afagent.Response{}, ctx.Err()
		}),
		func(context.Context) time.Duration { return 30 * time.Millisecond },
		time.Second,
	)
	_, err := m.Complete(context.Background(), afagent.Request{
		OnText: func(string) {},
	})
	if !errors.Is(err, afmodel.ErrFirstChunkTimeout) {
		t.Fatalf("expected ErrFirstChunkTimeout, got %v", err)
	}
}

func TestControllerDelegatesToHostRecoverModelErrorAndCountsRetainedTools(t *testing.T) {
	hostCalled := false
	seenRequestChars := 0
	calls := 0

	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{}, &afagent.ModelError{Status: 400, Err: errors.New("400 Bad Request")}
			}
			return afagent.Response{
				Message: afagent.Message{Role: afagent.Assistant, Content: "host recovered"},
			}, nil
		}),
		Tools: []afagent.ToolSpec{
			{Name: "big_tool", Description: strings.Repeat("d", 500), Schema: []byte(`{"type":"object"}`)},
		},
		OmitToolsWhenNoToolCalls: false,
		RecoverModelError: func(_ context.Context, _ int, _ afagent.Request, _ afagent.Response, _ error) (afagent.ModelRecovery, error) {
			hostCalled = true
			return afagent.ModelRecovery{Retry: true}, nil
		},
	}

	state := &afcompact.RunState{SynthesisForced: true}
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		EnableRecover: true,
		State:         state,
		IsUnstructuredOverflow: func(_ error, requestChars int) bool {
			seenRequestChars = requestChars
			return false
		},
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	res, err := loop.Run(context.Background(), []afagent.Message{{Role: afagent.User, Content: "hi"}})
	if err != nil {
		t.Fatalf("expected host RecoverModelError to recover, got %v", err)
	}
	if !hostCalled || res.Final != "host recovered" {
		t.Fatalf("hostCalled=%v final=%q", hostCalled, res.Final)
	}
	if seenRequestChars < 500 {
		t.Fatalf("expected retained tool schema to be counted in requestChars, got %d", seenRequestChars)
	}
}

func TestControllerSynthesisBudgetCountsRetainedToolSchemas(t *testing.T) {
	modelCalled := false
	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			modelCalled = true
			return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Content: "ok"}}, nil
		}),
		Tools: []afagent.ToolSpec{
			{Name: "big_tool", Description: strings.Repeat("d", 500), Schema: []byte(`{"type":"object"}`)},
		},
		OmitToolsWhenNoToolCalls: false,
	}

	// 100-token window -> 75 available tokens = 300 chars. Message ("hi") fits,
	// but with retained tool schemas (>500 chars) the synthesis request exceeds budget.
	state := &afcompact.RunState{SynthesisForced: true}
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Limits:       afcompact.ModelLimits{MaxTotalTokens: 100},
		EnableBudget: true,
		State:        state,
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	_, err := loop.Run(context.Background(), []afagent.Message{{Role: afagent.User, Content: "hi"}})
	var budgetErr *afcompact.ContextBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("expected *afcompact.ContextBudgetError when retained tool schemas exceed budget, got %v", err)
	}
	if modelCalled {
		t.Fatal("model should not be called when retained tool schemas push synthesis request over budget")
	}
	if state.LastBudgetCheck.ToolSchemaChars < 500 || state.LastBudgetCheck.EstimatedInputChars < 500 {
		t.Fatalf("expected ToolSchemaChars and EstimatedInputChars to include retained tools, got %+v", state.LastBudgetCheck)
	}
}

func TestControllerPrependedMessageResetsObservedPrefix(t *testing.T) {
	calls := 0
	var turn2Check afcompact.BudgetCheck
	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{
					Usage: afagent.Usage{InputTokens: 200},
					Message: afagent.Message{
						Role:      afagent.Assistant,
						ToolCalls: []afagent.ToolCall{{ID: "c1", Name: "echo", Arguments: `{}`}},
					},
				}, nil
			}
			return afagent.Response{
				Message: afagent.Message{Role: afagent.Assistant, Content: "done"},
			}, nil
		}),
		Tools: []afagent.ToolSpec{{Name: "echo", Schema: []byte(`{"type":"object"}`)}},
		Dispatch: func(_ context.Context, _ afagent.ToolCall) (string, error) {
			return "ok", nil
		},
		BeforeTurn: func(_ context.Context, turn int, messages []afagent.Message) ([]afagent.Message, error) {
			if turn == 2 {
				// Prepend a tiny notice: previously observed huge message shifts right and
				// must not be double-counted as new CharsSincePrompt.
				return append([]afagent.Message{{Role: afagent.User, Content: "notice"}}, messages...), nil
			}
			return messages, nil
		},
	}

	state := &afcompact.RunState{}
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Limits:       afcompact.ModelLimits{MaxTotalTokens: 2000},
		EnableBudget: true,
		State:        state,
		OnBudgetCheck: func(turn int, check afcompact.BudgetCheck) {
			if turn == 2 {
				turn2Check = check
			}
		},
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	res, err := loop.Run(context.Background(), []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("a", 800)},
	})
	if err != nil || res.Final != "done" {
		t.Fatalf("run failed: err=%v final=%q", err, res.Final)
	}
	if turn2Check.ObservedTokensUsed {
		t.Fatalf("prepended message must reset observed prefix instead of reusing stale prompt tokens: %+v", turn2Check)
	}
}

func TestControllerRecomputesRequestCharsWithPostChangeToolsForTurn(t *testing.T) {
	seenRequestChars := 0
	calls := 0
	smallTool := afagent.ToolSpec{Name: "small", Description: "tiny", Schema: []byte(`{"type":"object"}`)}
	biggerTool := afagent.ToolSpec{Name: "bigger", Description: strings.Repeat("h", 300), Schema: []byte(`{"type":"object"}`)}

	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{}, &afagent.ModelError{Status: 400, Err: errors.New("400 Bad Request")}
			}
			return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Content: "recovered"}}, nil
		}),
		OmitToolsWhenNoToolCalls: false,
		ToolsForTurn: func(_ context.Context, _ int, messages []afagent.Message) ([]afagent.ToolSpec, error) {
			for _, m := range messages {
				if m.Source == afagent.SourceLoop {
					return []afagent.ToolSpec{biggerTool}, nil
				}
			}
			return []afagent.ToolSpec{smallTool}, nil
		},
		RecoverModelError: func(_ context.Context, _ int, _ afagent.Request, _ afagent.Response, _ error) (afagent.ModelRecovery, error) {
			return afagent.ModelRecovery{
				Retry:    true,
				Messages: []afagent.Message{{Role: afagent.User, Content: "short"}},
			}, nil
		},
	}

	// 1200-token window -> 900 available tokens = 3600 chars; 85% synthesis = 3060 chars.
	// Message (~3000 chars) + smallTool (~75 chars) >= 3060 forces synthesis (appends
	// SourceLoop message), while 3000 + synthesis (~220) + biggerTool (~360) <= 3600 fits.
	// lastRequestChars must reflect biggerTool, not smallTool.
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Limits:        afcompact.ModelLimits{MaxTotalTokens: 1200},
		EnableBudget:  true,
		EnableRecover: true,
		IsUnstructuredOverflow: func(_ error, requestChars int) bool {
			seenRequestChars = requestChars
			return false
		},
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	res, err := loop.Run(context.Background(), []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("m", 3000)},
	})
	if err != nil || res.Final != "recovered" {
		t.Fatalf("run failed: err=%v final=%q", err, res.Final)
	}
	if seenRequestChars < 3500 {
		t.Fatalf("expected lastRequestChars to include post-synthesis biggerTool (>=3500), got %d", seenRequestChars)
	}
}

func TestControllerHostAdapterRetainsLatestUserDuringEmergencyRecovery(t *testing.T) {
	hostAd := afcompact.MessageAdapter(afcompact.MessageAdapterConfig{KeepRounds: 2})
	var seenMsgs []afagent.Message
	calls := 0
	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{}, &afagent.ModelError{Status: 400, Err: errors.New("prompt is too long")}
			}
			seenMsgs = req.Messages
			return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Content: "recovered"}}, nil
		}),
	}
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Adapter:       &hostAd,
		Summarizer:    &stubSummarizer{summary: "folded earlier history"},
		EnableRecover: true,
		IsOverflow:    func(error) bool { return true },
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	res, err := loop.Run(context.Background(), []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("old ", 400)},
		{Role: afagent.Assistant, Content: strings.Repeat("reply ", 400)},
		{Role: afagent.User, Content: "latest human goal verbatim"},
	})
	if err != nil || res.Final != "recovered" {
		t.Fatalf("run failed: err=%v final=%q", err, res.Final)
	}
	found := false
	for _, m := range seenMsgs {
		if m.Role == afagent.User && m.Content == "latest human goal verbatim" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("latest user request was not preserved verbatim during recovery: %+v", seenMsgs)
	}
}

func TestControllerHostRecoverReceivesEffectiveSynthesisRequest(t *testing.T) {
	var seenReq afagent.Request
	calls := 0
	loop := afagent.Loop{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{}, &afagent.ModelError{Status: 400, Err: errors.New("bad request")}
			}
			return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Content: "ok"}}, nil
		}),
		Tools:                    []afagent.ToolSpec{{Name: "search", Schema: []byte(`{"type":"object"}`)}},
		OmitToolsWhenNoToolCalls: true,
		RecoverModelError: func(_ context.Context, _ int, req afagent.Request, _ afagent.Response, _ error) (afagent.ModelRecovery, error) {
			seenReq = req
			return afagent.ModelRecovery{Retry: true}, nil
		},
	}
	// Trigger forced synthesis on turn 1 (1000 tokens -> 3000 budget, 85% = 2550).
	ctrl := afcompact.NewController(afcompact.ContextConfig{
		Limits:        afcompact.ModelLimits{MaxTotalTokens: 1000},
		EnableBudget:  true,
		EnableRecover: true,
	})
	defer ctrl.Close()
	ctrl.WrapLoop(&loop)

	res, err := loop.Run(context.Background(), []afagent.Message{
		{Role: afagent.User, Content: strings.Repeat("a", 2600)},
	})
	if err != nil || res.Final != "ok" {
		t.Fatalf("run failed: err=%v final=%q", err, res.Final)
	}
	if !seenReq.NoToolCalls || len(seenReq.Tools) != 0 {
		t.Fatalf("expected effective request with NoToolCalls=true and omitted tools, got NoToolCalls=%v tools=%d", seenReq.NoToolCalls, len(seenReq.Tools))
	}
}
