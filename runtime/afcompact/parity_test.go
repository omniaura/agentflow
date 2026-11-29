package afcompact

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/omniaura/agentflow/runtime/afagent"
)

func TestHeadTailAndUTF8(t *testing.T) {
	// Fits unchanged.
	if got := HeadTail("hello", 10, 4, nil); got != "hello" {
		t.Fatalf("got %q", got)
	}
	// Multi-byte UTF-8 boundaries preserved.
	s := strings.Repeat("é", 40) // 80 bytes
	got := HeadTail(s, 30, 3, func(omitted int) string {
		return fmt.Sprintf("[…%d…]", omitted)
	})
	if !utf8.ValidString(got) {
		t.Fatalf("invalid utf8: %q", got)
	}
	if !strings.Contains(got, "[…") || len(got) > 35 {
		t.Fatalf("got %q (len=%d)", got, len(got))
	}
	if UTF8Prefix("aé", 2) != 1 || UTF8Prefix("aé", 0) != 0 || UTF8Prefix("aé", 99) != 3 {
		t.Fatalf("UTF8Prefix unexpected")
	}
	if UTF8Suffix("aé", 1) != 3 || UTF8Suffix("aé", 2) != 1 || UTF8Suffix("aé", 0) != 3 || UTF8Suffix("aé", 99) != 0 {
		t.Fatalf("UTF8Suffix unexpected")
	}
}

func TestWorkingBudget(t *testing.T) {
	cases := [][2]int{
		{0, 64_000},
		{-1, 64_000},
		{128_000, 64_000},
		{200_000, 100_000},
		{400_000, 150_000},
		{1_000_000, 200_000},
		{1_050_000, 200_000},
	}
	for _, tc := range cases {
		if got := WorkingBudget(tc[0]); got != tc[1] {
			t.Errorf("WorkingBudget(%d) = %d, want %d", tc[0], got, tc[1])
		}
	}
}

func TestPruneTools(t *testing.T) {
	msgs := []afagent.Message{
		{Role: afagent.User, Content: "browse"},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{
			{ID: "b1", Name: "browser_open"},
			{ID: "s1", Name: "search"},
		}},
		{Role: afagent.Tool, ToolCallID: "b1", Content: "huge page 1"},
		{Role: afagent.Tool, ToolCallID: "s1", Content: "search result"},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{
			{ID: "b2", Name: "browser_observe"},
			{ID: "b3", Name: "browser_click"},
		}},
		{Role: afagent.Tool, ToolCallID: "b2", Content: "latest page 2"},
		{Role: afagent.Tool, ToolCallID: "b3", Content: "latest click"},
	}
	pruned, changed := PruneTools(
		msgs,
		func(name string) bool { return strings.HasPrefix(name, "browser_") },
		true,
		func(name, _ string) string { return "pruned:" + name },
	)
	if !changed {
		t.Fatal("expected change")
	}
	if msgs[2].Content != "huge page 1" {
		t.Fatal("input slice was mutated")
	}
	if pruned[2].Content != "pruned:browser_open" {
		t.Fatalf("pruned[2] = %q", pruned[2].Content)
	}
	if pruned[3].Content != "search result" || pruned[5].Content != "latest page 2" || pruned[6].Content != "latest click" {
		t.Fatalf("unexpected pruning: %+v", pruned)
	}
	// keepLatestBatch=false prunes all matching tools.
	prunedAll, changed := PruneTools(
		msgs,
		func(name string) bool { return strings.HasPrefix(name, "browser_") },
		false,
		func(name, _ string) string { return "pruned:" + name },
	)
	if !changed || prunedAll[5].Content != "pruned:browser_observe" || prunedAll[6].Content != "pruned:browser_click" {
		t.Fatalf("prunedAll = %+v", prunedAll)
	}
	// PartText tool payloads are also pruned and cleared.
	partMsgs := []afagent.Message{
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "p1", Name: "browser_open"}}},
		{Role: afagent.Tool, ToolCallID: "p1", Parts: []afagent.Part{
			{Kind: afagent.PartText, Text: "huge part payload"},
			{Kind: afagent.PartImage, URL: "https://example.com/a.png"},
		}},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "p2", Name: "browser_open"}}},
		{Role: afagent.Tool, ToolCallID: "p2", Content: "latest"},
	}
	prunedParts, changed := PruneTools(partMsgs, func(n string) bool { return n == "browser_open" }, true, func(n, raw string) string {
		return "pruned(" + raw + ")"
	})
	if !changed || prunedParts[1].Content != "pruned(huge part payload)" || len(prunedParts[1].Parts) != 1 || prunedParts[1].Parts[0].Kind != afagent.PartImage {
		t.Fatalf("prunedParts[1] = %+v", prunedParts[1])
	}
}

func TestFoldPreservePrefixDoesNotSplitToolCallFromResult(t *testing.T) {
	msgs := []afagent.Message{
		{Role: afagent.User, Content: "start"},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "c1", Name: "read"}}},
		{Role: afagent.Tool, ToolCallID: "c1", Content: "result-1"},
		{Role: afagent.Assistant, Content: "middle"},
		{Role: afagent.User, Content: "latest"},
	}
	// PreservePrefix=2 ends at index 1 (the assistant tool call); foldFrom must advance over index 2 (Tool).
	out, err := foldFrom(context.Background(), msgs, 1, 2, func(_ context.Context, folded []afagent.Message) (string, error) {
		if len(folded) != 1 || folded[0].Content != "middle" {
			t.Fatalf("folded = %+v, want only [middle]", folded)
		}
		return "sum", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 5 || out[1].Role != afagent.Assistant || out[2].Role != afagent.Tool || out[2].ToolCallID != "c1" {
		t.Fatalf("out = %+v", out)
	}
}

func TestDigestAllowsEmptySummaryWhenSplitsDisabled(t *testing.T) {
	msgs := []afagent.Message{
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "c1", Name: "read"}}},
		{Role: afagent.Tool, ToolCallID: "c1", Content: strings.Repeat("a", 50)},
	}
	out, err := Digest(context.Background(), msgs, 10, 25, 2, func(context.Context, afagent.ToolCall, int, int, string) (string, error) {
		return "", nil
	})
	if err != nil || len(out) != 2 {
		t.Fatalf("Digest err=%v out=%+v", err, out)
	}
}

func TestCompactorPreservePrefix(t *testing.T) {
	oldHistory := afagent.Message{Role: afagent.Tool, ToolCallID: "hist_1", Content: strings.Repeat("H", 2000)}
	msgs := []afagent.Message{
		{Role: afagent.User, Content: "prior turn"},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "hist_1", Name: "read"}}},
		oldHistory,
		{Role: afagent.User, Content: "current turn"},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "t1", Name: "read"}}},
		{Role: afagent.Tool, ToolCallID: "t1", Content: strings.Repeat("A", 2000)},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "t2", Name: "read"}}},
		{Role: afagent.Tool, ToolCallID: "t2", Content: strings.Repeat("B", 2000)},
		{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "t3", Name: "read"}}},
		{Role: afagent.Tool, ToolCallID: "t3", Content: strings.Repeat("C", 200)},
	}
	c := Compactor{
		Budget:         2000,
		At:             0.5,
		PreservePrefix: 4, // Protect indices 0..3 completely.
		KeepRounds:     1,
		Head:           20,
		Summarize: func(context.Context, []afagent.Message) (string, error) {
			return "folded suffix", nil
		},
	}
	out, err := c.BeforeTurn(context.Background(), 3, msgs)
	if err != nil {
		t.Fatalf("BeforeTurn err = %v", err)
	}
	if out[2].Content != oldHistory.Content {
		t.Fatalf("prefix message [2] was modified: len=%d want %d", len(out[2].Content), len(oldHistory.Content))
	}
	if out[3].Content != "current turn" {
		t.Fatalf("prefix message [3] = %q", out[3].Content)
	}
}

func TestCompactorMaxSplitDepthAndShouldSplit(t *testing.T) {
	t.Run("halves chunk on empty or retryable error", func(t *testing.T) {
		var calls atomic.Int32
		msgs := []afagent.Message{
			{Role: afagent.User, Content: "go"},
			{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "c1", Name: "fetch"}}},
			{Role: afagent.Tool, ToolCallID: "c1", Content: strings.Repeat("x", 400)},
		}
		c := Compactor{
			Budget:        80,
			At:            0.5,
			KeepResults:   1,
			DigestOver:    100,
			Chunk:         400,
			MaxSplitDepth: 2,
			SummarizeChunk: func(_ context.Context, _ afagent.ToolCall, _, _ int, chunk string) (string, error) {
				calls.Add(1)
				if len(chunk) > 200 {
					return "", nil // simulate reasoning model returning empty notes on large chunk
				}
				return fmt.Sprintf("ok(%d)", len(chunk)), nil
			},
		}
		out, err := c.BeforeTurn(context.Background(), 1, msgs)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if calls.Load() != 3 || !strings.Contains(out[2].Content, "ok(200)\n\nok(200)") {
			t.Fatalf("calls=%d content=%q", calls.Load(), out[2].Content)
		}
	})

	t.Run("empty leaf after exhausting MaxSplitDepth fails", func(t *testing.T) {
		msgs := []afagent.Message{
			{Role: afagent.User, Content: "go"},
			{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "c1", Name: "fetch"}}},
			{Role: afagent.Tool, ToolCallID: "c1", Content: strings.Repeat("x", 400)},
		}
		c := Compactor{
			Budget:        80,
			At:            0.5,
			KeepResults:   1,
			DigestOver:    100,
			Chunk:         400,
			MaxSplitDepth: 1,
			SummarizeChunk: func(context.Context, afagent.ToolCall, int, int, string) (string, error) {
				return "", nil
			},
		}
		if _, err := c.BeforeTurn(context.Background(), 1, msgs); err == nil {
			t.Fatal("expected error when empty summary persists at split depth 0")
		}
	})

	t.Run("ShouldSplit stops non-retryable error immediately", func(t *testing.T) {
		budgetErr := errors.New("budget exhausted")
		var calls atomic.Int32
		msgs := []afagent.Message{
			{Role: afagent.User, Content: "go"},
			{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "c1", Name: "fetch"}}},
			{Role: afagent.Tool, ToolCallID: "c1", Content: strings.Repeat("x", 400)},
		}
		c := Compactor{
			Budget:        80,
			At:            0.5,
			KeepResults:   1,
			DigestOver:    100,
			Chunk:         400,
			MaxSplitDepth: 2,
			ShouldSplit:   func(err error) bool { return !errors.Is(err, budgetErr) },
			SummarizeChunk: func(context.Context, afagent.ToolCall, int, int, string) (string, error) {
				calls.Add(1)
				return "", budgetErr
			},
		}
		_, err := c.BeforeTurn(context.Background(), 1, msgs)
		if !errors.Is(err, budgetErr) || calls.Load() != 1 {
			t.Fatalf("err=%v calls=%d", err, calls.Load())
		}
	})
}
