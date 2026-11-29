package agent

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

type chatLoopSummarizer struct{}

func (chatLoopSummarizer) SummarizeTurn(_ context.Context, _ string) (string, error) {
	return "brief summary of earlier turns", nil
}

func TestGeneratedChatLoopAgent(t *testing.T) {
	// 1. Dynamic .system none + .budget + .omittools force synthesis.
	state := &afcompact.RunState{}
	var captured afagent.Request
	agent := &ChatLoopAgent{
		System: "You are Ditto.",
		Model: afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			captured = req
			return afagent.Response{
				Message: afagent.Message{Role: afagent.Assistant, Content: "synthesized answer"},
			}, nil
		}),
		AdditionalTools: []afagent.ToolSpec{
			{Name: "lookup", Description: "lookup", Schema: []byte(`{"type":"object"}`)},
		},
		DispatchAdditional: func(_ context.Context, _ afagent.ToolCall) (string, error) {
			return "ok", nil
		},
		Context: afcompact.ContextConfig{
			Limits: afcompact.ModelLimits{MaxTotalTokens: 1000},
			Budget: afcompact.BudgetConfig{
				SynthesisPrompt: (&BudgetSynthesisNotice{}).String(),
			},
			State: state,
		},
	}
	res, err := agent.Run(t.Context(), afagent.Message{Role: afagent.User, Content: strings.Repeat("a", 2600)})
	if err != nil {
		t.Fatalf("budget synthesis Run failed: %v", err)
	}
	if res.Final != "synthesized answer" {
		t.Fatalf("Final = %q", res.Final)
	}
	if captured.System != "You are Ditto." {
		t.Fatalf("System = %q", captured.System)
	}
	if !captured.NoToolCalls || len(captured.Tools) != 0 || !state.SynthesisForced {
		t.Fatalf("expected .omittools + forced synthesis: NoToolCalls=%v tools=%d state=%+v", captured.NoToolCalls, len(captured.Tools), state)
	}

	// 2. .watchdog cancels a stalled streaming turn.
	watchdogAgent := &ChatLoopAgent{
		FirstChunkTimeout: 30 * time.Millisecond,
		StallTimeout:      time.Second,
		OnEvent:           func(afagent.Event) {},
		Model: afagent.ModelFunc(func(ctx context.Context, _ afagent.Request) (afagent.Response, error) {
			<-ctx.Done()
			return afagent.Response{}, ctx.Err()
		}),
	}
	if _, err := watchdogAgent.Run(t.Context(), afagent.Message{Role: afagent.User, Content: "hi"}); !errors.Is(err, afmodel.ErrFirstChunkTimeout) {
		t.Fatalf("expected ErrFirstChunkTimeout, got %v", err)
	}

	// 3. .recover catches provider 400 context overflow, lowers limits, compacts, and retries.
	recState := &afcompact.RunState{}
	calls := 0
	recAgent := &ChatLoopAgent{
		Model: afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			calls++
			if calls == 1 {
				return afagent.Response{}, &afagent.ModelError{
					Status: 400,
					Err:    errors.New("This model's maximum context length is 4096 tokens."),
				}
			}
			return afagent.Response{
				Message: afagent.Message{Role: afagent.Assistant, Content: "recovered ok"},
			}, nil
		}),
		Context: afcompact.ContextConfig{
			Limits:     afcompact.ModelLimits{MaxTotalTokens: 128000},
			Summarizer: chatLoopSummarizer{},
			State:      recState,
		},
	}
	recRes, err := recAgent.Run(
		t.Context(),
		afagent.Message{Role: afagent.User, Content: strings.Repeat("old context ", 400)},
		afagent.Message{Role: afagent.Assistant, Content: strings.Repeat("old reply ", 400)},
		afagent.Message{Role: afagent.User, Content: "latest question"},
	)
	if err != nil {
		t.Fatalf("recovery Run failed: %v", err)
	}
	if recRes.Final != "recovered ok" || calls != 2 || recState.Limits.ContextWindowTokens() != 4096 || recState.ContextCompactions != 1 {
		t.Fatalf("unexpected recovery result: final=%q calls=%d state=%+v", recRes.Final, calls, recState)
	}
}
