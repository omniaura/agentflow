package afcompact

import (
	"slices"
	"strings"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// PruneTools replaces the text of Tool messages (both Content and PartText
// parts) whose originating tool call name matches match using
// summarize(toolName, content). When keepLatestBatch is true, all matching
// tool calls from the newest assistant message that invoked any matching tool
// are left intact so the model keeps the most recent state while older results
// shrink. It never mutates msgs and reports whether any message was changed.
func PruneTools(msgs []afagent.Message, match func(toolName string) bool, keepLatestBatch bool, summarize func(toolName, content string) string) ([]afagent.Message, bool) {
	if match == nil || summarize == nil || len(msgs) == 0 {
		return msgs, false
	}
	matchedByID := make(map[string]string)
	keptIDs := make(map[string]struct{})
	foundLatest := false

	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != afagent.Assistant || len(m.ToolCalls) == 0 {
			continue
		}
		batchMatched := false
		for _, tc := range m.ToolCalls {
			if !match(tc.Name) {
				continue
			}
			matchedByID[tc.ID] = tc.Name
			if keepLatestBatch && !foundLatest {
				keptIDs[tc.ID] = struct{}{}
				batchMatched = true
			}
		}
		if batchMatched {
			foundLatest = true
		}
	}
	if len(matchedByID) <= len(keptIDs) {
		return msgs, false
	}

	var out []afagent.Message
	for i, m := range msgs {
		if m.Role != afagent.Tool {
			continue
		}
		toolName, ok := matchedByID[m.ToolCallID]
		if !ok {
			continue
		}
		if _, keep := keptIDs[m.ToolCallID]; keep {
			continue
		}
		rawText, hasTextParts := toolMessageText(m)
		next := summarize(toolName, rawText)
		if !hasTextParts && next == m.Content {
			continue
		}
		if out == nil {
			out = slices.Clone(msgs)
		}
		out[i].Content = next
		if hasTextParts {
			var keptParts []afagent.Part
			for _, p := range m.Parts {
				if p.Kind != afagent.PartText {
					keptParts = append(keptParts, p)
				}
			}
			out[i].Parts = keptParts
		}
	}
	if out == nil {
		return msgs, false
	}
	return out, true
}

func toolMessageText(m afagent.Message) (string, bool) {
	var hasTextParts bool
	for _, p := range m.Parts {
		if p.Kind == afagent.PartText {
			hasTextParts = true
			break
		}
	}
	if !hasTextParts {
		return m.Content, false
	}
	var b strings.Builder
	b.WriteString(m.Content)
	for _, p := range m.Parts {
		if p.Kind == afagent.PartText {
			b.WriteString(p.Text)
		}
	}
	return b.String(), true
}
