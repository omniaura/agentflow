package afagent

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestLoopDetector(t *testing.T) {
	var d LoopDetector
	single := []ToolCall{{ID: "1", Name: "search", Arguments: `{"q":"x"}`}}
	if _, ok := d.RecordTurn(1, single); ok {
		t.Fatal("detected on turn 1")
	}
	if _, ok := d.RecordTurn(2, single); ok {
		t.Fatal("detected on turn 2")
	}
	det, ok := d.RecordTurn(3, single)
	if !ok || det.Turn != 3 || det.ConsecutiveCalls != 3 || det.Call.Name != "search" {
		t.Fatalf("turn 3 = %+v %v", det, ok)
	}
	// Multi-tool turn resets streak.
	if _, ok := d.RecordTurn(4, []ToolCall{{Name: "search", Arguments: `{"q":"x"}`}, {Name: "other"}}); ok {
		t.Fatal("multi-tool turn should reset")
	}
	if _, ok := d.RecordTurn(5, single); ok {
		t.Fatal("should restart from 1 after reset")
	}
	// Different arguments reset streak.
	if _, ok := d.RecordTurn(6, []ToolCall{{Name: "search", Arguments: `{"q":"y"}`}}); ok {
		t.Fatal("different args should reset")
	}
	// Empty turn resets streak.
	if _, ok := d.RecordTurn(7, nil); ok {
		t.Fatal("empty turn should reset")
	}
}

func TestLoopMaxConsecutiveToolCallsBreaksLoopAndSynthesizes(t *testing.T) {
	same := Message{ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"id":1}`}}}
	model, reqs := script(t, same, same, same, Message{Content: "synthesized answer"})
	dispatched := 0
	var brokenEvents []Event
	l := Loop{
		Model:                   model,
		MaxTurns:                3,
		Tools:                   []ToolSpec{{Name: "lookup"}},
		MaxConsecutiveToolCalls: 3,
		LoopBreakResult:         `{"error":"loop"}`,
		LoopBreakMessage:        "Stop looping and answer now.",
		Dispatch: func(context.Context, ToolCall) (string, error) {
			dispatched++
			return "ok", nil
		},
		OnEvent: func(e Event) {
			if e.Kind == LoopBroken {
				brokenEvents = append(brokenEvents, e)
			}
		},
	}
	res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Final != "synthesized answer" || !res.LoopBroken || dispatched != 2 || len(brokenEvents) != 1 {
		t.Fatalf("res=%+v dispatched=%d brokenEvents=%d", res, dispatched, len(brokenEvents))
	}
	if len(*reqs) != 4 || !(*reqs)[3].NoToolCalls {
		t.Fatalf("expected 4th synthesis turn with NoToolCalls, got %d reqs", len(*reqs))
	}
	msgs := (*reqs)[3].Messages
	if msgs[len(msgs)-2].Content != `{"error":"loop"}` || msgs[len(msgs)-1].Content != "Stop looping and answer now." {
		t.Fatalf("tail = %+v", msgs[len(msgs)-2:])
	}
}

func TestLoopBreakOnLastTurnAfterCheckExtraTurn(t *testing.T) {
	same := Message{ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"id":1}`}}}
	// Turn 1: final answer rejected with ExtraTurn (maxTurns 1 -> 2, extraTurnUsed=true).
	// Turn 2: repeated tool call (with MaxConsecutiveToolCalls=1 so it breaks immediately on the new last turn).
	// Turn 3: synthesis turn granted by independent loopBreakExtraUsed.
	model, reqs := script(t, Message{Content: "bad"}, same, Message{Content: "good"})
	checks := 0
	l := Loop{
		Model:                   model,
		MaxTurns:                1,
		Tools:                   []ToolSpec{{Name: "lookup"}},
		MaxConsecutiveToolCalls: 1,
		Check: func(answer string) error {
			checks++
			if checks == 1 {
				return &AnswerFeedback{Message: "try again", ExtraTurn: true}
			}
			return nil
		},
		Dispatch: func(context.Context, ToolCall) (string, error) {
			t.Fatal("should not dispatch broken loop call")
			return "", nil
		},
	}
	res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Final != "good" || !res.LoopBroken || len(*reqs) != 3 || !(*reqs)[2].NoToolCalls {
		t.Fatalf("res=%+v reqs=%d", res, len(*reqs))
	}
}

func TestLoopBreakSecondTimeAtLimitDoesNotAppendUnansweredPrompt(t *testing.T) {
	same := Message{ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"id":1}`}}}
	// Turn 1 (maxTurns=1): breaks -> loopBreakExtraUsed=true, maxTurns=2, forceNoTools=true.
	// Turn 2: model answers "draft" which Check rejects with ExtraTurn -> extraTurnUsed=true, maxTurns=3.
	// Turn 3 (maxTurns=3): model calls same tool -> breaks a second time on last turn -> ErrMaxTurns without dangling LoopBreakMessage.
	model, _ := script(t, same, Message{Content: "draft"}, same)
	checks := 0
	l := Loop{
		Model:                   model,
		MaxTurns:                1,
		Tools:                   []ToolSpec{{Name: "lookup"}},
		MaxConsecutiveToolCalls: 1,
		LoopBreakMessage:        "STOP_PROMPT",
		Check: func(string) error {
			checks++
			return &AnswerFeedback{Message: "retry", ExtraTurn: true}
		},
		Dispatch: func(context.Context, ToolCall) (string, error) {
			t.Fatal("should not dispatch broken loop call")
			return "", nil
		},
	}
	res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
	if !errors.Is(err, ErrMaxTurns) {
		t.Fatalf("err = %v, want ErrMaxTurns", err)
	}
	last := res.Messages[len(res.Messages)-1]
	if last.Role != Tool || last.Content == "STOP_PROMPT" {
		t.Fatalf("last message should be the tool error, not an unanswered loop-break prompt: %+v", last)
	}
}

func TestLoopCleanStopFromHooks(t *testing.T) {
	t.Run("AfterTools", func(t *testing.T) {
		model, reqs := script(t, calls("show_table"))
		l := Loop{
			Model:    model,
			Tools:    []ToolSpec{{Name: "show_table"}},
			Dispatch: func(context.Context, ToolCall) (string, error) { return `{"ok":true}`, nil },
			AfterTools: func(_ context.Context, _ int, msgs []Message) ([]Message, error) {
				return msgs, Stop("view")
			},
		}
		res, err := l.Run(t.Context(), []Message{{Role: User, Content: "show"}})
		if err != nil || res.StopReason != "view" || len(*reqs) != 1 || len(res.Messages) != 3 {
			t.Fatalf("res=%+v err=%v reqs=%d", res, err, len(*reqs))
		}
	})
	t.Run("BeforeTurn", func(t *testing.T) {
		model, reqs := script(t, Message{Content: "never"})
		l := Loop{
			Model: model,
			BeforeTurn: func(_ context.Context, _ int, msgs []Message) ([]Message, error) {
				return append(msgs, Message{Role: User, Content: "steered"}), Stop("steered")
			},
		}
		res, err := l.Run(t.Context(), []Message{{Role: User, Content: "hi"}})
		if err != nil || res.StopReason != "steered" || len(*reqs) != 0 || len(res.Messages) != 2 {
			t.Fatalf("res=%+v err=%v reqs=%d", res, err, len(*reqs))
		}
	})
	t.Run("BeforeTools", func(t *testing.T) {
		model, _ := script(t, calls("send"))
		dispatched := 0
		l := Loop{
			Model:       model,
			BeforeTools: func(context.Context, int, Response, Usage) error { return Stop("awaiting_approval") },
			Dispatch:    func(context.Context, ToolCall) (string, error) { dispatched++; return "", nil },
		}
		res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if err != nil || res.StopReason != "awaiting_approval" || dispatched != 0 || res.Usage.InputTokens != 10 {
			t.Fatalf("res=%+v err=%v dispatched=%d", res, err, dispatched)
		}
		if len(res.Deferred) != 1 || res.Deferred[0].Name != "send" {
			t.Fatalf("Deferred = %+v, want [send]", res.Deferred)
		}
	})
}

func TestLoopToolsForTurnAndOmitToolsWhenNoToolCalls(t *testing.T) {
	model, reqs := script(t, calls("discover"), Message{Content: "done"})
	l := Loop{
		Model:                    model,
		MaxTurns:                 2,
		AnswerOnLastTurn:         true,
		OmitToolsWhenNoToolCalls: true,
		ToolsForTurn: func(_ context.Context, turn int, _ []Message) ([]ToolSpec, error) {
			if turn == 1 {
				return []ToolSpec{{Name: "discover"}}, nil
			}
			return []ToolSpec{{Name: "discover"}, {Name: "extra"}}, nil
		},
		Dispatch: func(context.Context, ToolCall) (string, error) { return "found extra", nil },
	}
	res, err := l.Run(t.Context(), []Message{{Role: User, Content: "hi"}})
	if err != nil || res.Final != "done" || !res.OutOfTurns {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len((*reqs)[0].Tools) != 1 || (*reqs)[0].NoToolCalls {
		t.Fatalf("turn 1 req = %+v", (*reqs)[0])
	}
	if len((*reqs)[1].Tools) != 0 || !(*reqs)[1].NoToolCalls {
		t.Fatalf("turn 2 should omit tools when OmitToolsWhenNoToolCalls=true: %+v", (*reqs)[1])
	}
}

func TestLoopValidateToolCallWithholdsInvalidWithoutCounting(t *testing.T) {
	for _, concurrency := range []int{1, 3} {
		model, _ := script(t,
			Message{ToolCalls: []ToolCall{
				{ID: "bad", Name: "search", Arguments: "not-json"},
				{ID: "ok", Name: "search", Arguments: `{"q":"a"}`},
			}},
			Message{Content: "done"},
		)
		var dispatched []string
		l := Loop{
			Model:        model,
			Concurrency:  concurrency,
			MaxToolCalls: 1,
			Tools:        []ToolSpec{{Name: "search"}},
			ValidateToolCall: func(_ context.Context, c ToolCall) error {
				if c.ID == "bad" {
					return errors.New("invalid JSON")
				}
				return nil
			},
			FormatToolError: func(err error) string { return `{"error":"` + err.Error() + `"}` },
			Dispatch: func(_ context.Context, c ToolCall) (string, error) {
				dispatched = append(dispatched, c.ID)
				return "found", nil
			},
		}
		res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if err != nil || res.Final != "done" || res.ToolCalls != 1 || strings.Join(dispatched, ",") != "ok" {
			t.Fatalf("concurrency=%d: res=%+v err=%v dispatched=%v", concurrency, res, err, dispatched)
		}
		if res.Messages[2].ToolCallID != "bad" || !res.Messages[2].IsError || res.Messages[2].Content != `{"error":"invalid JSON"}` {
			t.Fatalf("concurrency=%d: bad result = %+v", concurrency, res.Messages[2])
		}
		if res.Messages[3].ToolCallID != "ok" || res.Messages[3].IsError || res.Messages[3].Content != "found" {
			t.Fatalf("concurrency=%d: ok result = %+v", concurrency, res.Messages[3])
		}
	}
}

func TestLoopRecoverModelErrorAndUsagePreservation(t *testing.T) {
	calls := 0
	model := ModelFunc(func(_ context.Context, req Request) (Response, error) {
		calls++
		if calls == 1 {
			return Response{
				Usage:        Usage{InputTokens: 100, OutputTokens: 50, ReasoningTokens: 40},
				FinishReason: "length",
			}, ErrTruncated
		}
		return Response{
			Message: Message{Content: "recovered"},
			Usage:   Usage{InputTokens: 100, OutputTokens: 20, ReasoningTokens: 5},
		}, nil
	})
	retried := false
	l := Loop{
		Model:    model,
		MaxTurns: 1,
		RecoverModelError: func(_ context.Context, turn int, _ Request, _ Response, err error) (ModelRecovery, error) {
			if errors.Is(err, ErrTruncated) && !retried {
				retried = true
				return ModelRecovery{Retry: true}, nil
			}
			return ModelRecovery{}, nil
		},
	}
	res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
	if err != nil || res.Final != "recovered" || res.Turns != 1 || calls != 2 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, calls)
	}
	wantUsage := Usage{InputTokens: 200, OutputTokens: 70, ReasoningTokens: 45}
	if res.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", res.Usage, wantUsage)
	}
}

func TestLoopRecoverModelErrorCountedAtLimitAndJoinErrors(t *testing.T) {
	t.Run("counted retry on last turn preserves original model error", func(t *testing.T) {
		modelErr := errors.New("upstream overloaded")
		calls := 0
		l := Loop{
			Model: ModelFunc(func(context.Context, Request) (Response, error) {
				calls++
				return Response{}, modelErr
			}),
			MaxTurns: 1,
			RecoverModelError: func(context.Context, int, Request, Response, error) (ModelRecovery, error) {
				return ModelRecovery{Retry: true, CountTurn: true}, nil
			},
		}
		_, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if !errors.Is(err, modelErr) || errors.Is(err, ErrMaxTurns) || calls != 1 {
			t.Fatalf("err=%v calls=%d, want original modelErr without ErrMaxTurns", err, calls)
		}
	})
	t.Run("recovery failure joins original model error and recovery error", func(t *testing.T) {
		modelErr := errors.New("context too long")
		recErr := errors.New("compactor unavailable")
		l := Loop{
			Model: ModelFunc(func(context.Context, Request) (Response, error) {
				return Response{}, modelErr
			}),
			RecoverModelError: func(context.Context, int, Request, Response, error) (ModelRecovery, error) {
				return ModelRecovery{}, recErr
			},
		}
		_, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if !errors.Is(err, modelErr) || !errors.Is(err, recErr) {
			t.Fatalf("err=%v, want both modelErr and recErr joined", err)
		}
	})
}

func TestLoopPartialTextAndUsageOnCancel(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"canceled", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := ModelFunc(func(_ context.Context, req Request) (Response, error) {
				req.OnText("partial ")
				return Response{
					Message: Message{Content: "partial "},
					Usage:   Usage{InputTokens: 30, OutputTokens: 5},
				}, tc.err
			})
			l := Loop{Model: model, OnEvent: func(Event) {}}
			res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if res.Final != "partial " || res.Usage.InputTokens != 30 || res.Usage.OutputTokens != 5 {
				t.Fatalf("res = %+v", res)
			}
			if len(res.Messages) != 2 || res.Messages[1].Role != Assistant || res.Messages[1].Content != "partial " {
				t.Fatalf("messages = %+v, want preserved assistant partial message", res.Messages)
			}
		})
	}
}

func TestLoopStreamingLifecycleEvents(t *testing.T) {
	model := ModelFunc(func(_ context.Context, req Request) (Response, error) {
		if req.OnReasoning != nil {
			req.OnReasoning("think")
		}
		if req.OnReasoningDone != nil {
			req.OnReasoningDone()
		}
		if req.OnToolCallDelta != nil {
			req.OnToolCallDelta("c1", "search", `{"q":`)
			req.OnToolCallDelta("c1", "", `"ok"}`)
		}
		if req.OnToolCallDone != nil {
			req.OnToolCallDone("c1", "search")
		}
		return Response{Message: Message{Content: "done"}}, nil
	})
	var kinds []EventKind
	l := Loop{
		Model: model,
		OnEvent: func(e Event) {
			kinds = append(kinds, e.Kind)
		},
	}
	if _, err := l.Run(t.Context(), []Message{{Role: User, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	want := []EventKind{ReasoningDelta, ReasoningDone, ToolCallDelta, ToolCallDelta, ToolCallDone, ModelResponded}
	if len(kinds) != len(want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds[%d] = %v, want %v (%v)", i, kinds[i], want[i], kinds)
		}
	}
}

func TestLoopBreakOnAnswerOnLastTurnAndRecoveryToolRestriction(t *testing.T) {
	t.Run("loop break triggers on AnswerOnLastTurn last turn", func(t *testing.T) {
		same := Message{ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"id":1}`}}}
		model, reqs := script(t, same, same, same, Message{Content: "final answer"})
		l := Loop{
			Model:                   model,
			MaxTurns:                3,
			AnswerOnLastTurn:        true,
			Tools:                   []ToolSpec{{Name: "lookup"}},
			MaxConsecutiveToolCalls: 3,
			Dispatch:                func(context.Context, ToolCall) (string, error) { return "ok", nil },
		}
		res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if err != nil || !res.LoopBroken || res.Final != "final answer" || len(*reqs) != 4 || !(*reqs)[3].NoToolCalls {
			t.Fatalf("res=%+v err=%v reqs=%d", res, err, len(*reqs))
		}
	})

	t.Run("RecoverModelError preserves forceNoTools on synthesis retry and empty ToolsForTurn", func(t *testing.T) {
		same := Message{ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"id":1}`}}}
		call := 0
		var reqs []Request
		model := ModelFunc(func(_ context.Context, req Request) (Response, error) {
			reqs = append(reqs, req)
			call++
			switch call {
			case 1:
				return Response{Message: same}, nil
			case 2:
				return Response{}, ErrTruncated
			default:
				return Response{Message: Message{Content: "done"}}, nil
			}
		})
		l := Loop{
			Model:                   model,
			MaxTurns:                3,
			MaxConsecutiveToolCalls: 1,
			ToolsForTurn: func(_ context.Context, turn int, _ []Message) ([]ToolSpec, error) {
				if turn == 1 {
					return []ToolSpec{{Name: "lookup"}}, nil
				}
				return nil, nil
			},
			RecoverModelError: func(context.Context, int, Request, Response, error) (ModelRecovery, error) {
				return ModelRecovery{Retry: true}, nil
			},
		}
		res, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if err != nil || res.Final != "done" || len(reqs) != 3 {
			t.Fatalf("res=%+v err=%v reqs=%d", res, err, len(reqs))
		}
		if !reqs[1].NoToolCalls || !reqs[2].NoToolCalls {
			t.Fatalf("NoToolCalls lost: req1=%v req2=%v", reqs[1].NoToolCalls, reqs[2].NoToolCalls)
		}
	})

	t.Run("RecoverModelError skipped after text already streamed", func(t *testing.T) {
		recovered := false
		model := ModelFunc(func(_ context.Context, req Request) (Response, error) {
			req.OnText("partial")
			return Response{}, ErrTruncated
		})
		l := Loop{
			Model:   model,
			OnEvent: func(Event) {},
			RecoverModelError: func(context.Context, int, Request, Response, error) (ModelRecovery, error) {
				recovered = true
				return ModelRecovery{Retry: true}, nil
			},
		}
		_, err := l.Run(t.Context(), []Message{{Role: User, Content: "go"}})
		if !errors.Is(err, ErrTruncated) || recovered {
			t.Fatalf("err=%v recovered=%v, want ErrTruncated without recovery", err, recovered)
		}
	})
}
