package afagent

// DefaultMaxConsecutiveToolCalls is how many consecutive turns calling the same
// single tool with identical arguments LoopDetector allows before reporting a
// loop.
const DefaultMaxConsecutiveToolCalls = 3

// LoopDetection describes a repeated-tool-call loop caught by LoopDetector.
type LoopDetection struct {
	Call             ToolCall
	Turn             int
	ConsecutiveCalls int
}

// LoopDetector tracks consecutive single-tool turns and reports when a model
// repeats the same tool call with identical arguments without making progress.
// The zero value uses DefaultMaxConsecutiveToolCalls.
type LoopDetector struct {
	// MaxConsecutive is the consecutive identical single-tool call count that
	// triggers detection. Zero or negative uses DefaultMaxConsecutiveToolCalls.
	MaxConsecutive int

	lastCall         ToolCall
	consecutiveCount int
}

// RecordTurn records the tool calls requested on a turn. Empty turns and
// multi-tool turns reset the consecutive streak. It returns the detection
// details and true once the streak reaches MaxConsecutive.
func (d *LoopDetector) RecordTurn(turn int, calls []ToolCall) (LoopDetection, bool) {
	if len(calls) != 1 {
		d.Reset()
		return LoopDetection{}, false
	}
	call := calls[0]
	if d.consecutiveCount > 0 && call.Name == d.lastCall.Name && call.Arguments == d.lastCall.Arguments {
		d.consecutiveCount++
	} else {
		d.lastCall = ToolCall{Name: call.Name, Arguments: call.Arguments}
		d.consecutiveCount = 1
	}
	limit := d.MaxConsecutive
	if limit <= 0 {
		limit = DefaultMaxConsecutiveToolCalls
	}
	if d.consecutiveCount >= limit {
		return LoopDetection{
			Call:             call,
			Turn:             turn,
			ConsecutiveCalls: d.consecutiveCount,
		}, true
	}
	return LoopDetection{}, false
}

// Reset clears the tracked streak.
func (d *LoopDetector) Reset() {
	d.lastCall = ToolCall{}
	d.consecutiveCount = 0
}
