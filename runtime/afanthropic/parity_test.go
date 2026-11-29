package afanthropic

import (
	"context"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/runtime/afagent"
)

func TestStreamingLifecycleCallbacks(t *testing.T) {
	f := &fakeClaude{answers: [][]string{answer("tool_use",
		`{"type":"thinking","thinking":"plan","signature":"sig-1"}`,
		`{"type":"text","text":"Working"}`,
		`{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"id":"A-1"}}`)}}
	var events []string
	resp, err := newModel(t, f).Complete(context.Background(), afagent.Request{
		Messages:        []afagent.Message{{Role: afagent.User, Content: "go"}},
		OnReasoning:     func(s string) { events = append(events, "reason:"+s) },
		OnReasoningDone: func() { events = append(events, "reason_done") },
		OnText:          func(s string) { events = append(events, "text:"+s) },
		OnToolCallDelta: func(id, name, args string) { events = append(events, "tc_delta:"+id+":"+name+":"+args) },
		OnToolCallDone:  func(id, name string) { events = append(events, "tc_done:"+id+":"+name) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "Working" || len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	want := []string{
		"reason:plan",
		"reason_done",
		"text:Working",
		`tc_delta:toolu_1:lookup:{"id":"A-1"}`,
		"tc_done:toolu_1:lookup",
	}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %v\nwant   = %v", events, want)
	}
}
