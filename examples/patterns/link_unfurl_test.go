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
