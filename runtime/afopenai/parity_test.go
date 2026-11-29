package afopenai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/omniaura/agentflow/runtime/afagent"
)

func TestChatCompletionsStreamingLifecycleAndReasoningTokens(t *testing.T) {
	chunk := func(delta, finish string) string {
		fr := "null"
		if finish != "" {
			fr = `"` + finish + `"`
		}
		return `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + fr + `}]}`
	}
	f := &fakeOpenAI{chunks: []string{
		chunk(`{"role":"assistant","reasoning_content":"step 1"}`, ""),
		chunk(`{"reasoning":" step 2"}`, ""),
		chunk(`{"content":"Hello"}`, ""),
		chunk(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"id\":"}}]}`, ""),
		chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`, ""),
		chunk(`{}`, "tool_calls"),
		`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130,"completion_tokens_details":{"reasoning_tokens":12}}}`,
	}}
	var events []string
	resp, err := newModel(t, f).Complete(context.Background(), afagent.Request{
		Messages:        []afagent.Message{{Role: afagent.User, Content: "hi"}},
		OnReasoning:     func(s string) { events = append(events, "reason:"+s) },
		OnReasoningDone: func() { events = append(events, "reason_done") },
		OnText:          func(s string) { events = append(events, "text:"+s) },
		OnToolCallDelta: func(id, name, args string) { events = append(events, "tc_delta:"+id+":"+name+":"+args) },
		OnToolCallDone:  func(id, name string) { events = append(events, "tc_done:"+id+":"+name) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.ReasoningTokens != 12 {
		t.Fatalf("ReasoningTokens = %d, want 12", resp.Usage.ReasoningTokens)
	}
	want := []string{
		"reason:step 1",
		"reason: step 2",
		"reason_done",
		"text:Hello",
		`tc_delta:call_1:lookup:{"id":`,
		`tc_delta:call_1:lookup:1}`,
		"tc_done:call_1:lookup",
	}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %v\nwant   = %v", events, want)
	}
}

func TestResponsesStreamingLifecycleAndTransientStreamError(t *testing.T) {
	t.Run("emits reasoning done, tool call delta/done, and reasoning tokens", func(t *testing.T) {
		sse := strings.Join([]string{
			`event: response.reasoning_summary_text.delta` + "\n" + `data: {"type":"response.reasoning_summary_text.delta","delta":"thinking"}`,
			`event: response.reasoning_summary_text.done` + "\n" + `data: {"type":"response.reasoning_summary_text.done","text":"thinking"}`,
			`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_item_1","type":"function_call","call_id":"call_9","name":"search","arguments":""}}`,
			`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_item_1","delta":"{\"q\":"}`,
			`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_item_1","delta":"\"go\"}"}`,
			`event: response.function_call_arguments.done` + "\n" + `data: {"type":"response.function_call_arguments.done","item_id":"fc_item_1","name":"search","arguments":"{\"q\":\"go\"}"}`,
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"id":"fc_item_1","type":"function_call","call_id":"call_9","name":"search","arguments":"{\"q\":\"go\"}"}],"usage":{"input_tokens":50,"output_tokens":20,"input_tokens_details":{"cached_tokens":10},"output_tokens_details":{"reasoning_tokens":7}}}}`,
		}, "\n\n") + "\n\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sse)
		}))
		t.Cleanup(srv.Close)
		c := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
		var events []string
		resp, err := (&ResponsesModel{Client: &c, Model: "o3"}).Complete(context.Background(), afagent.Request{
			Messages:        []afagent.Message{{Role: afagent.User, Content: "hi"}},
			OnReasoning:     func(s string) { events = append(events, "reason:"+s) },
			OnReasoningDone: func() { events = append(events, "reason_done") },
			OnToolCallDelta: func(id, name, args string) { events = append(events, "tc_delta:"+id+":"+name+":"+args) },
			OnToolCallDone:  func(id, name string) { events = append(events, "tc_done:"+id+":"+name) },
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Usage.ReasoningTokens != 7 {
			t.Fatalf("ReasoningTokens = %d, want 7", resp.Usage.ReasoningTokens)
		}
		want := []string{
			"reason:thinking",
			"reason_done",
			`tc_delta:call_9:search:{"q":`,
			`tc_delta:call_9:search:"go"}`,
			"tc_done:call_9:search",
		}
		if strings.Join(events, "|") != strings.Join(want, "|") {
			t.Fatalf("events = %v\nwant   = %v", events, want)
		}
	})

	t.Run("transient stream error wraps ModelError and preserves partial tool call", func(t *testing.T) {
		sse := strings.Join([]string{
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"partial "}`,
			`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"search","arguments":""}}`,
			`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"q\":\"go\"}"}`,
			`event: error` + "\n" + `data: {"type":"error","code":"rate_limit_exceeded","message":"slow down"}`,
		}, "\n\n") + "\n\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sse)
		}))
		t.Cleanup(srv.Close)
		c := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
		resp, err := (&ResponsesModel{Client: &c, Model: "o3"}).Complete(context.Background(), afagent.Request{
			Messages: []afagent.Message{{Role: afagent.User, Content: "hi"}},
			OnText:   func(string) {},
		})
		var me *afagent.ModelError
		if !errors.As(err, &me) || me.Status != 429 {
			t.Fatalf("err = %#v, want ModelError status 429", err)
		}
		if resp.Message.Content != "partial " || len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Arguments != `{"q":"go"}` {
			t.Fatalf("partial resp = %+v", resp)
		}
	})
}
