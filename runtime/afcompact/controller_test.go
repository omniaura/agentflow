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
