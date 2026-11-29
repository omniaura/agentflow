package decl

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParseAgent(t *testing.T) {
	src := ".agent support\n.system Support Agent\n.tools lookup_order, offer_refund\n.maxturns 8\n.returns verdict\n.serve POST /support/chat\nAnswers questions.\n\n.agent bare\n"
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := Agent{Name: "support", System: "Support Agent", Tools: []string{"lookup_order", "offer_refund"}, MaxTurns: 8, Returns: "verdict", ServeMethod: "POST", ServePath: "/support/chat", Description: "Answers questions.", End: strings.Index(src, ".agent bare")}
	if len(f.Agents) != 2 || !reflect.DeepEqual(*f.Agents[0], want) {
		t.Fatalf("got %+v\nwant %+v", f.Agents[0], want)
	}
	if b := f.Agents[1]; b.Name != "bare" || b.Tools != nil || b.System != "" {
		t.Fatalf("bare = %+v", b)
	}
	sec, err := ParseSection([]byte(src), 0, want.End)
	if a, ok := sec.(*Agent); !ok || err != nil || a.Name != "support" {
		t.Fatalf("ParseSection = %#v, %v", sec, err)
	}
}

func TestParseAgentErrors(t *testing.T) {
	for _, tt := range []struct{ src, msg string }{
		{".agent\n", `agent name ""`},
		{".agent a\n.system\n", ".system needs the title"},
		{".agent a\n.tools\n", ".tools needs tool names"},
		{".agent a\n.tools x, x\n", ".tools lists x twice"},
		{".agent a\n.maxturns 0\n", ".maxturns needs a positive integer"},
		{".agent a\n.returns\n", ".returns needs the name of an .output"},
		{".agent a\n.serve GET /x\n", ".serve needs POST or PUT and a path"},
		{".agent a\n.serve POST x\n", ".serve needs POST or PUT and a path"},
		{".agent a\n.returns two words\n", ".returns needs the name of an .output"},
		{".agent a\n.agent a\n", `agent "a" is declared twice`},
	} {
		_, err := Parse([]byte(tt.src))
		var de *Error
		if !errors.As(err, &de) || !strings.Contains(de.Msg, tt.msg) {
			t.Errorf("%q: got %v, want %q", tt.src, err, tt.msg)
		}
	}
}

func TestParseAgentMaxCalls(t *testing.T) {
	f, err := Parse([]byte(".agent x\n.maxcalls 6\n.maxturns 5\n"))
	if err != nil || f.Agents[0].MaxToolCalls != 6 || f.Agents[0].MaxTurns != 5 {
		t.Fatalf("got %v, %+v", err, f.Agents)
	}
	for _, v := range []string{"", "0", "-1", "six"} {
		if _, err := Parse([]byte(".agent x\n.maxcalls " + v + "\n")); err == nil || !strings.Contains(err.Error(), ".maxcalls needs a positive integer") {
			t.Errorf(".maxcalls %q: %v", v, err)
		}
	}
}

func TestParseAgentRuntimeDirectives(t *testing.T) {
	src := strings.Join([]string{
		".agent chat_loop",
		".system none",
		".maxturns 20",
		".loopbreak 4",
		".omittools",
		".watchdog 90s 120s",
		".compact 2",
		".budget 0.70 0.85",
		".proactive 0.75 0.90 0.10",
		".recover",
		"Main chat loop.",
	}, "\n") + "\n"
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Agents) != 1 {
		t.Fatalf("got %d agents", len(f.Agents))
	}
	a := f.Agents[0]
	if !a.SystemNone || a.System != "" {
		t.Errorf("system = (%q, none=%v)", a.System, a.SystemNone)
	}
	if a.MaxTurns != 20 || a.LoopBreak != 4 || !a.OmitTools {
		t.Errorf("loop opts = %+v", a)
	}
	if a.WatchdogFirstChunk.Seconds() != 90 || a.WatchdogStall.Seconds() != 120 {
		t.Errorf("watchdog = (%v, %v)", a.WatchdogFirstChunk, a.WatchdogStall)
	}
	if !a.Compact || a.CompactKeepRounds != 2 {
		t.Errorf("compact = (%v, %d)", a.Compact, a.CompactKeepRounds)
	}
	if !a.Budget || a.BudgetCompactRatio != 0.70 || a.BudgetSynthesisRatio != 0.85 {
		t.Errorf("budget = (%v, %v, %v)", a.Budget, a.BudgetCompactRatio, a.BudgetSynthesisRatio)
	}
	if !a.Proactive || a.ProactiveStartRatio != 0.75 || a.ProactiveBlockingRatio != 0.90 || a.ProactiveMinYield != 0.10 {
		t.Errorf("proactive = (%v, %v, %v, %v)", a.Proactive, a.ProactiveStartRatio, a.ProactiveBlockingRatio, a.ProactiveMinYield)
	}
	if !a.Recover {
		t.Errorf("expected Recover=true")
	}

	// Default .compact and 2-arg .proactive.
	f2, err := Parse([]byte(".agent x\n.compact\n.proactive 0.75 0.90\n"))
	if err != nil {
		t.Fatal(err)
	}
	if f2.Agents[0].CompactKeepRounds != 2 || f2.Agents[0].ProactiveMinYield != 0.10 {
		t.Fatalf("defaults = %+v", f2.Agents[0])
	}
}

func TestParseAgentRuntimeDirectiveErrors(t *testing.T) {
	for _, tt := range []struct{ src, msg string }{
		{".agent a\n.loopbreak 0\n", ".loopbreak needs a positive integer"},
		{".agent a\n.omittools yes\n", ".omittools takes no arguments"},
		{".agent a\n.watchdog 90s\n", ".watchdog needs <first_chunk> <stall>"},
		{".agent a\n.watchdog 0s 0s\n", ".watchdog needs non-negative durations"},
		{".agent a\n.watchdog -1s 10s\n", ".watchdog needs non-negative durations"},
		{".agent a\n.compact 0\n", ".compact keep_rounds must be a positive integer"},
		{".agent a\n.compact 1 2\n", ".compact takes an optional positive keep_rounds"},
		{".agent a\n.budget 0.85 0.70\n", ".budget needs 0 < compact_ratio < synthesis_ratio <= 1"},
		{".agent a\n.budget 0.70 1.2\n", ".budget needs 0 < compact_ratio < synthesis_ratio <= 1"},
		{".agent a\n.proactive 0.90 0.75\n", ".proactive needs 0 < start < blocking <= 1"},
		{".agent a\n.proactive 0.75 0.90 0\n", ".proactive needs 0 < start < blocking <= 1 and 0 < min_yield < 1"},
		{".agent a\n.proactive 0.75 0.90 1.0\n", ".proactive needs 0 < start < blocking <= 1"},
		{".agent a\n.recover extra\n", ".recover takes no arguments"},
	} {
		_, err := Parse([]byte(tt.src))
		var de *Error
		if !errors.As(err, &de) || !strings.Contains(de.Msg, tt.msg) {
			t.Errorf("%q: got %v, want %q", tt.src, err, tt.msg)
		}
	}
}
