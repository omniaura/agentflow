package patterns_test

import (
	"context"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/examples/patterns"
	"github.com/omniaura/agentflow/runtime/afagent"
)

type stubXTools struct {
	calls []patterns.UnfurlXPostArgs
}

func (s *stubXTools) UnfurlXPost(_ context.Context, args patterns.UnfurlXPostArgs) (string, error) {
	s.calls = append(s.calls, args)
	return "Here's the content of the post:\n@" + args.Username + " (" + args.PostId + "): shipping tokenizer patterns!", nil
}

type captureModel struct {
	seenMessages []afagent.Message
}

func (m *captureModel) Complete(_ context.Context, req afagent.Request) (afagent.Response, error) {
	m.seenMessages = append([]afagent.Message(nil), req.Messages...)
	return afagent.Response{
		Message: afagent.Message{
			Role:    afagent.Assistant,
			Content: "Summarized the unfurled X post.",
		},
	}, nil
}

func TestLinkAssistantRunsPatternToolBeforeModelReply(t *testing.T) {
	tools := &stubXTools{}
	model := &captureModel{}
	agent := &patterns.LinkAssistantAgent{
		Model: model,
		Tools: tools,
	}

	res, err := agent.Run(
		context.Background(),
		&patterns.LinkAssistant{},
		afagent.Message{
			Role:    afagent.User,
			Content: "What do you think of https://x.com/omniaura/status/189000111222333?s=20 ?",
		},
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Final != "Summarized the unfurled X post." {
		t.Fatalf("Final = %q", res.Final)
	}
	if len(tools.calls) != 1 {
		t.Fatalf("expected 1 unfurl_x_post call, got %d", len(tools.calls))
	}
	got := tools.calls[0]
	if got.Url != "https://x.com/omniaura/status/189000111222333?s=20" || got.Username != "omniaura" || got.PostId != "189000111222333" {
		t.Fatalf("unexpected args: %+v", got)
	}
	if len(model.seenMessages) != 3 {
		t.Fatalf("expected [user, assistant(tool_call), tool(result)] before model call, got %d messages", len(model.seenMessages))
	}
	if model.seenMessages[2].Role != afagent.Tool || !strings.Contains(model.seenMessages[2].Content, "shipping tokenizer patterns!") {
		t.Fatalf("unexpected tool result message: %+v", model.seenMessages[2])
	}
}

func TestParseXStatusLinkTypedMatches(t *testing.T) {
	matches := patterns.ParseXStatusLink("Compare https://twitter.com/jack/status/20 and https://x.com/sama/status/999!")
	if len(matches) != 2 {
		t.Fatalf("expected 2 matches, got %d", len(matches))
	}
	if matches[0].Args.Username != "jack" || matches[0].Args.PostId != "20" {
		t.Fatalf("match[0] = %+v", matches[0])
	}
	if matches[1].Args.Username != "sama" || matches[1].Args.PostId != "999" {
		t.Fatalf("match[1] = %+v", matches[1])
	}
}

func TestLinkAssistantDoesNotRedispatchPatternOnReplay(t *testing.T) {
	tools := &stubXTools{}
	model := &captureModel{}
	agent := &patterns.LinkAssistantAgent{
		Model: model,
		Tools: tools,
	}

	// Simulate a resumed/replayed transcript that already contains pattern_1.
	history := []afagent.Message{
		{
			Role:    afagent.User,
			Content: "Check https://x.com/omniaura/status/189000111222333",
		},
		{
			Role: afagent.Assistant,
			ToolCalls: []afagent.ToolCall{
				{ID: "pattern_1", Name: "unfurl_x_post", Arguments: `{"url":"https://x.com/omniaura/status/189000111222333","username":"omniaura","post_id":"189000111222333"}`},
			},
		},
		{
			Role:       afagent.Tool,
			ToolCallID: "pattern_1",
			Content:    "cached content",
		},
	}

	if _, err := agent.Run(context.Background(), &patterns.LinkAssistant{}, history...); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("expected 0 redispatched calls on replay, got %d", len(tools.calls))
	}
}

func TestLinkAssistantRespectsValidateToolCallAndContentWithParts(t *testing.T) {
	tools := &stubXTools{}
	model := &captureModel{}
	agent := &patterns.LinkAssistantAgent{
		Model: model,
		Tools: tools,
		ValidateToolCall: func(_ context.Context, call afagent.ToolCall) error {
			if call.Name == "unfurl_x_post" {
				return context.Canceled
			}
			return nil
		},
	}

	_, err := agent.Run(
		context.Background(),
		&patterns.LinkAssistant{},
		afagent.Message{
			Role:    afagent.User,
			Content: "Look at https://x.com/omniaura/status/189000111222333",
			Parts: []afagent.Part{
				{Kind: afagent.PartText, Text: "extra note"},
			},
		},
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("expected ValidateToolCall rejection to block tool execution, got %d calls", len(tools.calls))
	}
	if len(model.seenMessages) != 3 || !model.seenMessages[2].IsError {
		t.Fatalf("expected error tool result recorded for rejected pattern call, got %+v", model.seenMessages)
	}
}

func TestLinkAssistantDeduplicatesIdenticalContentAndPartText(t *testing.T) {
	tools := &stubXTools{}
	model := &captureModel{}
	agent := &patterns.LinkAssistantAgent{
		Model: model,
		Tools: tools,
	}

	text := "Look at https://x.com/omniaura/status/189000111222333"
	if _, err := agent.Run(
		context.Background(),
		&patterns.LinkAssistant{},
		afagent.Message{
			Role:    afagent.User,
			Content: text,
			Parts: []afagent.Part{
				{Kind: afagent.PartText, Text: text},
			},
		},
	); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(tools.calls) != 1 {
		t.Fatalf("expected 1 unfurl_x_post call when Content and PartText are identical, got %d", len(tools.calls))
	}
}
