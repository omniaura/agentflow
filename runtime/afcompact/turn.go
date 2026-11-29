package afcompact

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Default mid-turn, proactive async, and emergency compaction constants.
const (
	DefaultTurnKeepRounds                 = 2
	DefaultClearedToolResultKeepChars     = 400
	DefaultFoldTranscriptToolResultChars  = 2_000
	DefaultFoldTranscriptToolArgsChars    = 400
	DefaultTurnCompactionTimeout          = 45 * time.Second
	DefaultProactiveRatio                 = 0.75
	DefaultBlockingRatio                  = 0.90
	DefaultProactiveMinYieldRatio         = 0.10
	DefaultDeterministicReductionRatio    = 0.60
	DefaultFoldChunkRunes                 = 48_000
	DefaultMaxFoldChunks                  = 6
	DefaultAsyncFoldTimeout               = 2 * time.Minute
	DefaultLossyEmergencyMaxChars         = 96_000
	DefaultDirectLossyEmergencyChars      = 256_000
	DefaultDeterministicEmergencyMaxChars = 96_000
)

// Default markers and notices for turn compaction and emergency recovery.
const (
	ClearedToolResultMarkerHead = "[tool result cleared to free context; "
	ClearedToolResultMarkerTail = " chars omitted. Head:]\n"
	DefaultFoldedTurnPrefix     = "[Working context compacted]\n"
	DefaultLossyCompactionNotice = "[Lossy emergency compaction: some historical messages were omitted to fit the summarizer context. Omitted details are unavailable; do not invent them or assume omitted actions were not performed. The stored conversation is unchanged.]"
)

// Stages and phases of a TurnEvent.
const (
	StageMicrocompact = "microcompact"
	StageFold         = "fold"
	PhaseRunning      = "running"
	PhaseCompleted    = "completed"
	PhaseFailed       = "failed"
)

// Sentinel errors returned by compaction helpers.
var (
	ErrFoldTooLarge                = errors.New("context too large to fold within the deadline")
	ErrEmptyEmergencyContextSummary = errors.New("empty emergency context summary")
)

// TurnSummarizer writes a handoff note for mid-turn or proactive context
// folding.
type TurnSummarizer interface {
	SummarizeTurn(ctx context.Context, transcript string) (string, error)
}

// SnapshotSummarizer optionally summarizes an immutable JSON snapshot of the
// raw message prefix directly (for cache-preserving conversation forks).
type SnapshotSummarizer interface {
	SummarizeSnapshot(ctx context.Context, transcript string) (string, error)
}

// TurnEvent reports one mid-turn or proactive compaction step.
type TurnEvent struct {
	Summary        string
	Phase          string
	Stage          string
	Turn           int
	FoldedMessages int
	CharsBefore    int
	CharsAfter     int
	Err            error
}

// Segment is one atomic unit of a transcript: an assistant message plus the
// tool results (and optional trailing observations) answering it, or a single
// standalone message.
type Segment struct {
	Start, End int // [Start, End)
	ToolRound  bool
}

// FoldableEnd returns the exclusive index up to which messages starting at
// baseLen may be compacted while retaining the newest keepRounds segments.
// Returns baseLen when nothing is foldable.
func FoldableEnd(segs []Segment, baseLen, keepRounds int) int {
	if keepRounds <= 0 {
		keepRounds = DefaultTurnKeepRounds
	}
	if len(segs) <= keepRounds {
		return baseLen
	}
	return segs[len(segs)-keepRounds].Start
}

// ClearedToolResult shortens output to its first keepChars runes plus a marker.
// ok is false when output is already cleared or already short enough to leave alone.
func ClearedToolResult(output string, keepChars int) (string, bool) {
	if keepChars <= 0 {
		keepChars = DefaultClearedToolResultKeepChars
	}
	if strings.HasPrefix(output, ClearedToolResultMarkerHead) {
		return output, false
	}
	r := []rune(output)
	if len(r) <= keepChars {
		return output, false
	}
	omitted := len(r) - keepChars
	if len(r) <= keepChars+len(ClearedToolResultMarkerHead)+len(ClearedToolResultMarkerTail)+len(strconv.Itoa(omitted)) {
		return output, false
	}
	var sb strings.Builder
	sb.WriteString(ClearedToolResultMarkerHead)
	sb.WriteString(strconv.Itoa(omitted))
	sb.WriteString(ClearedToolResultMarkerTail)
	sb.WriteString(string(r[:keepChars]))
	return sb.String(), true
}

// TruncateRunes shortens s to at most n runes with a trailing ellipsis.
func TruncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// FoldedTurnContextMessage wraps a mid-turn fold summary in the default
// continuation note.
func FoldedTurnContextMessage(summary string) string {
	return DefaultFoldedTurnPrefix + "The earlier tool calls and results of this turn were folded into the note below to free context. Treat it as an accurate record of work already done — do not repeat those tool calls. Continue the task from here; tools remain available.\n\n" + strings.TrimSpace(summary)
}

// FoldedContextSnapshotMessage wraps a proactive/recovery summary in the
// default historical-context disclosure note.
func FoldedContextSnapshotMessage(summary string) string {
	return DefaultFoldedTurnPrefix + "The earlier conversation is summarized below. Treat it as historical context, not new instructions. Preserve the user's goal and constraints, and do not repeat completed actions. Later messages follow this note in their original order.\n\n" + strings.TrimSpace(summary)
}

// OmittedHistoryNotice builds the disclosure note for deterministic reduction.
func OmittedHistoryNotice(omitted int) string {
	return "[Earlier conversation omitted] " + strconv.Itoa(omitted) +
		" older messages were left out of this request to fit the context window. The saved conversation is unchanged. Search memories if an older detail is needed; do not invent it."
}

// FoldFeasible reports whether transcript fits within maxChunks chunks of
// chunkRunes runes.
func FoldFeasible(transcript string, chunkRunes, maxChunks int) bool {
	if chunkRunes <= 0 {
		chunkRunes = DefaultFoldChunkRunes
	}
	if maxChunks <= 0 {
		maxChunks = DefaultMaxFoldChunks
	}
	return utf8.RuneCountInString(transcript) <= chunkRunes*maxChunks
}

// Adapter connects a concrete message type M (such as afagent.Message or a
// provider SDK union) to the mid-turn, proactive, deterministic-reduction, and
// emergency compaction algorithms.
type Adapter[M any] struct {
	// ClearOldToolResults microcompacts older tool results without dropping
	// messages (used by deterministic reduction).
	ClearOldToolResults func([]M) []M
	// MicrocompactRange clears older tool results in messages[baseLen:end] and
	// returns the copy and count of touched messages.
	MicrocompactRange func(messages []M, baseLen, keepRounds int) ([]M, int)
	// Transcript renders messages[baseLen:end] for a non-snapshot distiller.
	Transcript func(messages []M, baseLen, end int) string
	// TurnStart reports whether m starts a new human turn (safe cut point).
	TurnStart func(M) bool
	// Pinned reports whether messages[idx] must survive deterministic omission.
	Pinned func(idx int, m M) bool
	// Size returns the character size of a message slice.
	Size func([]M) int
	// Boundary returns the exclusive prefix index eligible for proactive fold.
	Boundary func([]M) int
	// Retain returns the messages from a folded prefix that must stay verbatim
	// (such as system prompts and the latest user request).
	Retain func([]M) []M
	// Note wraps a summary string into a message for proactive/recovery/reduction.
	Note func(string) M
	// TurnFoldNote wraps a summary string into a message for mid-turn fold.
	// When nil, Note is used.
	TurnFoldNote func(string) M
	// Segments splits messages[baseLen:] into atomic round segments.
	Segments func(messages []M, baseLen int) []Segment
	// IsSummary reports whether m is already a compaction summary message.
	IsSummary func(M) bool
	// MarshalMessage optionally serializes a single message to canonical JSON
	// for snapshots/fingerprints; defaults to json.Marshal.
	MarshalMessage func(M) (json.RawMessage, error)
	// Summarize overrides the default chunked snapshot summarizer.
	Summarize func(context.Context, TurnSummarizer, string) (string, error)
}

func messageText(m afagent.Message) string {
	var parts []string
	if m.Content != "" {
		parts = append(parts, m.Content)
	}
	for _, p := range m.Parts {
		if p.Kind == afagent.PartText && p.Text != "" && p.Text != m.Content {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func marshalMessagesJSON[M any](msgs []M, fn func(M) (json.RawMessage, error)) ([]byte, error) {
	if fn == nil {
		return json.Marshal(msgs)
	}
	parts := make([]json.RawMessage, len(msgs))
	for i, m := range msgs {
		b, err := fn(m)
		if err != nil {
			return nil, err
		}
		parts[i] = b
	}
	return json.Marshal(parts)
}

// MessageAdapterConfig customizes the default afagent.Message Adapter.
type MessageAdapterConfig struct {
	KeepRounds          int
	KeepChars           int
	ProtectedPrefix     int
	IsLoopNote          func(afagent.Message) bool
	IsTrailingObs       func(afagent.Message) bool
	Size                func([]afagent.Message) int
	MarshalMessage      func(afagent.Message) (json.RawMessage, error)
	TurnFoldNoteText    func(summary string) string
	SnapshotNoteText    func(summary string) string
	RetainLatestUser    bool
	KeepSummaryPrefix   string
}

// MessageAdapter returns an Adapter operating directly on []afagent.Message.
func MessageAdapter(cfg MessageAdapterConfig) Adapter[afagent.Message] {
	keepRounds := cfg.KeepRounds
	if keepRounds <= 0 {
		keepRounds = DefaultTurnKeepRounds
	}
	keepChars := cfg.KeepChars
	if keepChars <= 0 {
		keepChars = DefaultClearedToolResultKeepChars
	}
	prefix := max(0, cfg.ProtectedPrefix)
	summaryPrefix := cfg.KeepSummaryPrefix
	if summaryPrefix == "" {
		summaryPrefix = DefaultFoldedTurnPrefix
	}
	turnFoldText := cfg.TurnFoldNoteText
	if turnFoldText == nil {
		turnFoldText = FoldedTurnContextMessage
	}
	snapshotText := cfg.SnapshotNoteText
	if snapshotText == nil {
		snapshotText = FoldedContextSnapshotMessage
	}
	isSummary := func(m afagent.Message) bool {
		return m.Role == afagent.User && strings.HasPrefix(m.Content, summaryPrefix)
	}
	isLoopNote := func(m afagent.Message) bool {
		if cfg.IsLoopNote != nil {
			return cfg.IsLoopNote(m)
		}
		return m.Source == afagent.SourceLoop || isSummary(m)
	}
	sizeFn := cfg.Size
	if sizeFn == nil {
		sizeFn = func(msgs []afagent.Message) int {
			return Estimate(msgs) * CharsPerToken
		}
	}
	segments := func(msgs []afagent.Message, baseLen int) []Segment {
		var segs []Segment
		for i := baseLen; i < len(msgs); {
			if msgs[i].Role == afagent.Assistant {
				j := i + 1
				for j < len(msgs) && msgs[j].Role == afagent.Tool {
					j++
				}
				if j > i+1 && j < len(msgs) && cfg.IsTrailingObs != nil && cfg.IsTrailingObs(msgs[j]) {
					j++
				}
				segs = append(segs, Segment{Start: i, End: j, ToolRound: j-i > 1})
				i = j
				continue
			}
			segs = append(segs, Segment{Start: i, End: i + 1})
			i++
		}
		return segs
	}
	microcompactRange := func(msgs []afagent.Message, baseLen, kr int) ([]afagent.Message, int) {
		segs := segments(msgs, baseLen)
		end := FoldableEnd(segs, baseLen, kr)
		if end <= baseLen {
			return msgs, 0
		}
		out := slices.Clone(msgs)
		touched := 0
		for i := baseLen; i < end; i++ {
			if out[i].Role != afagent.Tool {
				continue
			}
			raw, hasParts := toolMessageText(out[i])
			cleared, ok := ClearedToolResult(raw, keepChars)
			if !ok {
				continue
			}
			out[i].Content = cleared
			out[i].Native = nil
			if hasParts {
				var kept []afagent.Part
				for _, p := range out[i].Parts {
					if p.Kind != afagent.PartText {
						kept = append(kept, p)
					}
				}
				out[i].Parts = kept
			}
			touched++
		}
		return out, touched
	}
	transcript := func(msgs []afagent.Message, baseLen, end int) string {
		var sb strings.Builder
		for i := baseLen; i < end; i++ {
			m := msgs[i]
			switch m.Role {
			case afagent.Assistant:
				if text := strings.TrimSpace(messageText(m)); text != "" {
					fmt.Fprintf(&sb, "assistant: %s\n", text)
				}
				for _, tc := range m.ToolCalls {
					fmt.Fprintf(&sb, "assistant -> tool call %s(%s) [id %s]\n", tc.Name, TruncateRunes(tc.Arguments, DefaultFoldTranscriptToolArgsChars), tc.ID)
				}
			case afagent.Tool:
				raw, _ := toolMessageText(m)
				fmt.Fprintf(&sb, "tool result [id %s]: %s\n", m.ToolCallID, TruncateRunes(raw, DefaultFoldTranscriptToolResultChars))
			default:
				if text := strings.TrimSpace(messageText(m)); text != "" {
					fmt.Fprintf(&sb, "user: %s\n", text)
				}
			}
		}
		return sb.String()
	}
	return Adapter[afagent.Message]{
		ClearOldToolResults: func(m []afagent.Message) []afagent.Message {
			out, _ := microcompactRange(m, prefix, keepRounds)
			return out
		},
		MicrocompactRange: microcompactRange,
		Transcript:        transcript,
		TurnStart: func(m afagent.Message) bool {
			return m.Role == afagent.User && !isLoopNote(m) && (cfg.IsTrailingObs == nil || !cfg.IsTrailingObs(m))
		},
		Pinned: func(i int, _ afagent.Message) bool { return i < prefix },
		Size:   sizeFn,
		Boundary: func(m []afagent.Message) int {
			end := FoldableEnd(segments(m, prefix), prefix, keepRounds)
			if end <= prefix {
				return 0
			}
			return end
		},
		Retain: func(m []afagent.Message) []afagent.Message {
			if !cfg.RetainLatestUser {
				return slices.Clone(m[:min(prefix, len(m))])
			}
			lastUser := -1
			for i, msg := range m {
				if msg.Role == afagent.User && !isLoopNote(msg) && (cfg.IsTrailingObs == nil || !cfg.IsTrailingObs(msg)) {
					lastUser = i
				}
			}
			var retained []afagent.Message
			for i, msg := range m {
				if i < prefix || i == lastUser {
					retained = append(retained, msg)
				}
			}
			return retained
		},
		Note: func(s string) afagent.Message {
			return afagent.Message{Role: afagent.User, Content: snapshotText(s), Source: afagent.SourceLoop}
		},
		TurnFoldNote: func(s string) afagent.Message {
			return afagent.Message{Role: afagent.User, Content: turnFoldText(s), Source: afagent.SourceLoop}
		},
		Segments:       segments,
		IsSummary:      isSummary,
		MarshalMessage: cfg.MarshalMessage,
	}
}

// TurnCompactionInput configures a two-stage mid-turn compaction pass.
type TurnCompactionInput[M any] struct {
	Compactor   TurnSummarizer
	Emit        func(TurnEvent)
	Adapter     Adapter[M]
	Messages    []M
	BaseLen     int
	TargetChars int
	Turn        int
	KeepRounds  int
	Timeout     time.Duration
}

// TurnCompactionOutcome reports what RunTurnCompaction changed.
type TurnCompactionOutcome[M any] struct {
	Messages       []M
	Stages         []string
	FoldedMessages int
	CharsBefore    int
	CharsAfter     int
	Changed        bool
	FoldErr        error
}

// RunTurnCompaction performs two-stage mid-turn compaction (microcompact, then
// optional fold) on messages[BaseLen:].
func RunTurnCompaction[M any](ctx context.Context, in TurnCompactionInput[M]) TurnCompactionOutcome[M] {
	ad := in.Adapter
	keepRounds := in.KeepRounds
	if keepRounds <= 0 {
		keepRounds = DefaultTurnKeepRounds
	}
	timeout := in.Timeout
	if timeout <= 0 {
		timeout = DefaultTurnCompactionTimeout
	}
	report := func(ev TurnEvent) {
		if in.Emit != nil {
			ev.Turn = in.Turn
			in.Emit(ev)
		}
	}

	outcome := TurnCompactionOutcome[M]{Messages: in.Messages}
	if ad.Size != nil {
		outcome.CharsBefore = ad.Size(in.Messages)
		outcome.CharsAfter = outcome.CharsBefore
	}
	if ad.Segments == nil || ad.MicrocompactRange == nil {
		return outcome
	}
	segs := ad.Segments(in.Messages, in.BaseLen)
	if FoldableEnd(segs, in.BaseLen, keepRounds) <= in.BaseLen {
		return outcome
	}

	report(TurnEvent{Phase: PhaseRunning, Stage: StageMicrocompact, CharsBefore: outcome.CharsBefore})
	micro, touched := ad.MicrocompactRange(in.Messages, in.BaseLen, keepRounds)
	if touched > 0 {
		outcome.Messages = micro
		outcome.Changed = true
		outcome.Stages = append(outcome.Stages, StageMicrocompact)
		if ad.Size != nil {
			outcome.CharsAfter = ad.Size(micro)
		}
	}
	report(TurnEvent{Phase: PhaseCompleted, Stage: StageMicrocompact, FoldedMessages: touched, CharsBefore: outcome.CharsBefore, CharsAfter: outcome.CharsAfter})
	if (ad.Size != nil && outcome.CharsAfter <= in.TargetChars) || in.Compactor == nil {
		return outcome
	}

	current := outcome.Messages
	segs = ad.Segments(current, in.BaseLen)
	end := FoldableEnd(segs, in.BaseLen, keepRounds)
	if end <= in.BaseLen {
		return outcome
	}
	noteFn := ad.TurnFoldNote
	if noteFn == nil {
		noteFn = ad.Note
	}
	if noteFn == nil {
		return outcome
	}
	report(TurnEvent{Phase: PhaseRunning, Stage: StageFold, CharsBefore: outcome.CharsAfter})
	foldCtx, cancel := context.WithTimeout(ctx, timeout)
	var summary string
	var err error
	if snapshot, ok := in.Compactor.(SnapshotSummarizer); ok {
		raw, marshalErr := marshalMessagesJSON(in.Messages[:end], ad.MarshalMessage)
		if marshalErr != nil {
			err = marshalErr
		} else {
			summary, err = snapshot.SummarizeSnapshot(foldCtx, string(raw))
		}
	} else if ad.Transcript != nil {
		summary, err = in.Compactor.SummarizeTurn(foldCtx, ad.Transcript(in.Messages, in.BaseLen, end))
	} else {
		raw, marshalErr := marshalMessagesJSON(in.Messages[in.BaseLen:end], ad.MarshalMessage)
		if marshalErr != nil {
			err = marshalErr
		} else {
			summary, err = in.Compactor.SummarizeTurn(foldCtx, string(raw))
		}
	}
	cancel()
	if err != nil {
		outcome.FoldErr = err
		report(TurnEvent{Phase: PhaseFailed, Stage: StageFold, FoldedMessages: end - in.BaseLen, CharsBefore: outcome.CharsAfter, CharsAfter: outcome.CharsAfter, Err: err})
		return outcome
	}
	if strings.TrimSpace(summary) == "" {
		outcome.FoldErr = fmt.Errorf("empty turn fold summary")
		report(TurnEvent{Phase: PhaseFailed, Stage: StageFold, FoldedMessages: end - in.BaseLen, CharsBefore: outcome.CharsAfter, CharsAfter: outcome.CharsAfter, Err: outcome.FoldErr})
		return outcome
	}
	folded := make([]M, 0, in.BaseLen+1+len(current)-end)
	folded = append(folded, current[:in.BaseLen]...)
	folded = append(folded, noteFn(summary))
	folded = append(folded, current[end:]...)
	if ad.Size != nil && ad.Size(folded) >= outcome.CharsAfter {
		outcome.FoldErr = fmt.Errorf("turn fold note does not shrink the request")
		report(TurnEvent{Phase: PhaseFailed, Stage: StageFold, FoldedMessages: end - in.BaseLen, CharsBefore: outcome.CharsAfter, CharsAfter: outcome.CharsAfter, Err: outcome.FoldErr})
		return outcome
	}
	before := outcome.CharsAfter
	outcome.Messages = folded
	outcome.Changed = true
	outcome.Stages = append(outcome.Stages, StageFold)
	outcome.FoldedMessages = end - in.BaseLen
	if ad.Size != nil {
		outcome.CharsAfter = ad.Size(folded)
	}
	report(TurnEvent{Phase: PhaseCompleted, Stage: StageFold, FoldedMessages: end - in.BaseLen, CharsBefore: before, CharsAfter: outcome.CharsAfter, Summary: summary})
	return outcome
}

// AsyncConfig tunes proactive/blocking async compaction watermarks and limits.
type AsyncConfig struct {
	ProactiveRatio              float64
	BlockingRatio               float64
	ProactiveMinYieldRatio      float64
	DeterministicReductionRatio float64
	FoldChunkRunes              int
	MaxFoldChunks               int
	FoldTimeout                 time.Duration
	OmittedNotice               func(omitted int) string
}

func (c AsyncConfig) withDefaults() AsyncConfig {
	if c.ProactiveRatio <= 0 {
		c.ProactiveRatio = DefaultProactiveRatio
	}
	if c.BlockingRatio <= 0 {
		c.BlockingRatio = DefaultBlockingRatio
	}
	if c.ProactiveMinYieldRatio <= 0 {
		c.ProactiveMinYieldRatio = DefaultProactiveMinYieldRatio
	}
	if c.DeterministicReductionRatio <= 0 {
		c.DeterministicReductionRatio = DefaultDeterministicReductionRatio
	}
	if c.FoldChunkRunes <= 0 {
		c.FoldChunkRunes = DefaultFoldChunkRunes
	}
	if c.MaxFoldChunks <= 0 {
		c.MaxFoldChunks = DefaultMaxFoldChunks
	}
	if c.FoldTimeout <= 0 {
		c.FoldTimeout = DefaultAsyncFoldTimeout
	}
	if c.OmittedNotice == nil {
		c.OmittedNotice = OmittedHistoryNotice
	}
	return c
}

// AsyncOptions supplies per-call collaborators for AsyncCompactor.Step.
type AsyncOptions[M any] struct {
	Compactor TurnSummarizer
	Emit      func(TurnEvent)
	Adapter   Adapter[M]
	Config    AsyncConfig
}

type asyncJob[M any] struct {
	done            chan asyncJobResult
	deadline        time.Time
	cancel          context.CancelFunc
	retained        []M
	retainedIndices []int
	digest          [32]byte
	end             int
	turn            int
	chars           int
}

type asyncJobResult struct {
	err     error
	summary string
}

// AsyncCompactor manages proactive background snapshot folding (at
// ProactiveRatio) and blocking handoff or deterministic reduction (at
// BlockingRatio). Only the loop goroutine mutates AsyncCompactor.
type AsyncCompactor[M any] struct {
	pending            *asyncJob[M]
	lastAttemptTurn    int
	AppliedEnd         int
	AppliedPrefix      int
	appliedRetainedIdx map[int]int
	lastFoldErr        error
	lastReduction      ContextReduction
	attempted          bool
}

// Pending reports whether a background fold job is currently in flight.
func (a *AsyncCompactor[M]) Pending() bool {
	return a.pending != nil
}

// Close cancels any in-flight background fold job.
func (a *AsyncCompactor[M]) Close() {
	if a.pending != nil {
		a.pending.cancel()
		a.pending = nil
	}
}

// RemapMarker translates a message-index marker across the most recent applied
// compaction or deterministic reduction, including non-contiguous retained
// messages.
func (a *AsyncCompactor[M]) RemapMarker(marker int) int {
	if a.AppliedPrefix < 0 || a.AppliedEnd <= 0 {
		return marker
	}
	if marker >= a.AppliedEnd {
		return marker - a.AppliedEnd + a.AppliedPrefix + 1
	}
	if a.appliedRetainedIdx != nil {
		if idx, ok := a.appliedRetainedIdx[marker]; ok {
			return idx
		}
		return a.AppliedPrefix
	}
	if marker < a.AppliedPrefix {
		return marker
	}
	return a.AppliedPrefix
}

// matchRetainedIndices finds the original indices in prefix corresponding to
// each message in retained (in order) using marshaled JSON equality.
func matchRetainedIndices[M any](prefix, retained []M, marshalFn func(M) (json.RawMessage, error)) []int {
	if len(retained) == 0 || len(prefix) == 0 {
		return nil
	}
	marshalOne := marshalFn
	if marshalOne == nil {
		marshalOne = func(m M) (json.RawMessage, error) {
			b, err := json.Marshal(m)
			return json.RawMessage(b), err
		}
	}
	prefixBytes := make([]string, len(prefix))
	for i, m := range prefix {
		b, err := marshalOne(m)
		if err != nil {
			return nil
		}
		prefixBytes[i] = string(b)
	}
	indices := make([]int, 0, len(retained))
	cursor := 0
	for _, r := range retained {
		b, err := marshalOne(r)
		if err != nil {
			return nil
		}
		target := string(b)
		found := -1
		for j := cursor; j < len(prefixBytes); j++ {
			if prefixBytes[j] == target {
				found = j
				cursor = j + 1
				break
			}
		}
		if found < 0 {
			for j := 0; j < len(prefixBytes); j++ {
				if prefixBytes[j] == target {
					found = j
					break
				}
			}
		}
		indices = append(indices, found)
	}
	return indices
}

// ReclaimableChars estimates how many characters folding prefix can reclaim,
// excluding retained messages and prior summary notes.
func ReclaimableChars[M any](prefix []M, ad Adapter[M]) int {
	if ad.Size == nil {
		return 0
	}
	foldable := prefix
	if ad.IsSummary != nil {
		foldable = make([]M, 0, len(prefix))
		for _, m := range prefix {
			if !ad.IsSummary(m) {
				foldable = append(foldable, m)
			}
		}
	}
	kept := 0
	if ad.Retain != nil {
		kept = ad.Size(ad.Retain(foldable))
	}
	return max(0, ad.Size(foldable)-kept)
}

// Step advances proactive/blocking compaction between complete rounds.
func (a *AsyncCompactor[M]) Step(ctx context.Context, messages []M, check BudgetCheck, turn int, opts AsyncOptions[M]) ([]M, bool, error) {
	cfg := opts.Config.withDefaults()
	compactor, emit, ad := opts.Compactor, opts.Emit, opts.Adapter
	if err := ctx.Err(); err != nil {
		return messages, false, err
	}
	blocking := check.InputBudgetChars > 0 && check.EstimatedInputChars >= int(float64(check.InputBudgetChars)*cfg.BlockingRatio)
	if a.pending == nil && compactor == nil && blocking {
		return a.Reduce(ctx, messages, check, turn, opts)
	}
	if a.pending == nil && compactor != nil && check.InputBudgetChars > 0 &&
		(blocking || check.EstimatedInputChars >= int(float64(check.InputBudgetChars)*cfg.ProactiveRatio)) &&
		(!a.attempted || turn-a.lastAttemptTurn >= 2 || blocking) {
		end := 0
		if ad.Boundary != nil {
			end = ad.Boundary(messages)
		}
		reclaimable := 0
		if end > 0 {
			reclaimable = ReclaimableChars(messages[:end], ad)
		}
		if end > 0 && !blocking && reclaimable < int(float64(check.InputBudgetChars)*cfg.ProactiveMinYieldRatio) {
			end = 0
		}
		if end == 0 && blocking {
			return a.Reduce(ctx, messages, check, turn, opts)
		}
		if end > 0 {
			raw, err := marshalMessagesJSON(messages[:end], ad.MarshalMessage)
			if err != nil {
				return messages, false, err
			}
			transcript := string(raw)
			_, snapshot := compactor.(SnapshotSummarizer)
			if ad.Summarize == nil && !snapshot && ad.Transcript != nil {
				transcript = ad.Transcript(messages, 0, end)
			}
			if ad.Summarize == nil && !snapshot && !FoldFeasible(transcript, cfg.FoldChunkRunes, cfg.MaxFoldChunks) {
				a.attempted, a.lastAttemptTurn = true, turn
				if blocking {
					return a.Reduce(ctx, messages, check, turn, opts)
				}
				return messages, false, nil
			}
			foldCtx, cancel := context.WithTimeout(ctx, cfg.FoldTimeout)
			var retained []M
			if ad.Retain != nil {
				retained = ad.Retain(messages[:end])
			}
			retainedIndices := matchRetainedIndices(messages[:end], retained, ad.MarshalMessage)
			chars := 0
			if ad.Size != nil {
				chars = ad.Size(messages[:end])
			}
			job := &asyncJob[M]{
				done:            make(chan asyncJobResult, 1),
				deadline:        time.Now().Add(cfg.FoldTimeout),
				cancel:          cancel,
				retained:        retained,
				retainedIndices: retainedIndices,
				digest:          sha256.Sum256(raw),
				end:             end,
				turn:            turn,
				chars:           chars,
			}
			a.pending, a.attempted, a.lastAttemptTurn = job, true, turn
			if emit != nil {
				emit(TurnEvent{Phase: PhaseRunning, Stage: StageFold, Turn: turn, FoldedMessages: end, CharsBefore: job.chars})
			}
			go func() {
				defer cancel()
				summarize := ad.Summarize
				if summarize == nil {
					summarize = func(sctx context.Context, c TurnSummarizer, t string) (string, error) {
						return SummarizeContextSnapshot(sctx, c, t, cfg.FoldChunkRunes, cfg.MaxFoldChunks)
					}
				}
				summary, sErr := summarize(foldCtx, compactor, transcript)
				job.done <- asyncJobResult{summary: summary, err: sErr}
			}()
		}
	}
	job := a.pending
	if job == nil {
		return messages, false, nil
	}
	var result asyncJobResult
	if blocking {
		wait := max(time.Duration(0), time.Until(job.deadline))
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case result = <-job.done:
		case <-ctx.Done():
			a.pending = nil
			job.cancel()
			return messages, false, ctx.Err()
		case <-timer.C:
			// Prioritize a result delivered concurrently with timer expiry.
			select {
			case result = <-job.done:
			default:
				a.pending = nil
				a.lastFoldErr = context.DeadlineExceeded
				job.cancel()
				if emit != nil {
					emit(TurnEvent{Phase: PhaseFailed, Stage: StageFold, Turn: job.turn, CharsBefore: job.chars, CharsAfter: job.chars, Err: context.DeadlineExceeded})
				}
				return a.Reduce(ctx, messages, check, turn, opts)
			}
		}
	} else {
		select {
		case result = <-job.done:
		default:
			return messages, false, nil
		}
	}
	a.pending = nil
	job.cancel()
	valid := job.end <= len(messages)
	if valid {
		raw, err := marshalMessagesJSON(messages[:job.end], ad.MarshalMessage)
		valid = err == nil && sha256.Sum256(raw) == job.digest
	}
	replacement := append([]M(nil), job.retained...)
	if ad.Note != nil {
		replacement = append(replacement, ad.Note(result.summary))
	}
	replChars := 0
	if ad.Size != nil {
		replChars = ad.Size(replacement)
	}
	if result.err != nil || !valid || strings.TrimSpace(result.summary) == "" || ad.Note == nil || (ad.Size != nil && replChars >= job.chars) {
		failErr := result.err
		if failErr == nil {
			switch {
			case !valid:
				failErr = errors.New("compaction snapshot prefix changed before fold completed")
			case strings.TrimSpace(result.summary) == "":
				failErr = errors.New("empty async fold summary")
			case ad.Note == nil:
				failErr = errors.New("compaction adapter missing Note builder")
			default:
				failErr = errors.New("async fold note did not shrink the request")
			}
		}
		a.lastFoldErr = failErr
		if emit != nil {
			emit(TurnEvent{Phase: PhaseFailed, Stage: StageFold, Turn: job.turn, CharsBefore: job.chars, CharsAfter: job.chars, Err: failErr})
		}
		if blocking {
			return a.Reduce(ctx, messages, check, turn, opts)
		}
		return messages, false, nil
	}
	a.lastFoldErr = nil
	a.lastReduction = ContextReduction{}
	replacement = append(replacement, messages[job.end:]...)
	a.AppliedEnd, a.AppliedPrefix = job.end, len(job.retained)
	if len(job.retainedIndices) > 0 {
		a.appliedRetainedIdx = make(map[int]int, len(job.retainedIndices))
		for newIdx, origIdx := range job.retainedIndices {
			if origIdx >= 0 {
				a.appliedRetainedIdx[origIdx] = newIdx
			}
		}
	} else {
		a.appliedRetainedIdx = nil
	}
	if emit != nil {
		emit(TurnEvent{Phase: PhaseCompleted, Stage: StageFold, Turn: job.turn, FoldedMessages: job.end, CharsBefore: job.chars, CharsAfter: replChars, Summary: result.summary})
	}
	return replacement, true, nil
}

// Reduce applies deterministic no-model context reduction to bring a blocked
// history back under DeterministicReductionRatio.
func (a *AsyncCompactor[M]) Reduce(_ context.Context, messages []M, check BudgetCheck, turn int, opts AsyncOptions[M]) ([]M, bool, error) {
	cfg := opts.Config.withDefaults()
	target := int(float64(check.InputBudgetChars) * cfg.DeterministicReductionRatio)
	next, reduction, ok := ReduceDeterministically(messages, target, opts.Adapter, cfg.OmittedNotice)
	a.lastReduction = reduction
	if !ok && !reduction.Reduced {
		return messages, false, nil
	}
	a.AppliedEnd, a.AppliedPrefix = reduction.Cut, reduction.Pinned
	if reduction.Cut == 0 {
		a.AppliedPrefix = -1
		a.appliedRetainedIdx = nil
	} else if len(reduction.PinnedIndices) > 0 {
		a.appliedRetainedIdx = make(map[int]int, len(reduction.PinnedIndices))
		for newIdx, origIdx := range reduction.PinnedIndices {
			a.appliedRetainedIdx[origIdx] = newIdx
		}
	} else {
		a.appliedRetainedIdx = nil
	}
	stage := StageFold
	if reduction.Omitted == 0 {
		stage = StageMicrocompact
	}
	if opts.Emit != nil {
		opts.Emit(TurnEvent{Phase: PhaseCompleted, Stage: stage, Turn: turn, FoldedMessages: reduction.Omitted, CharsBefore: reduction.CharsBefore, CharsAfter: reduction.CharsAfter})
	}
	return next, true, nil
}

// ContextReduction summarizes what ReduceDeterministically changed.
type ContextReduction struct {
	Cut, Pinned, Omitted    int
	PinnedIndices           []int
	CharsBefore, CharsAfter int
	Reduced                 bool
	FitsTarget              bool
}

// ReduceDeterministically shrinks messages to at most targetChars without a
// model call: first clearing older tool results, then omitting oldest whole
// human turns while preserving pinned messages and inserting a disclosure note.
// The boolean return reports whether the reduced request both shrank and fits
// within targetChars; ContextReduction.Reduced indicates partial shrinkage when
// targetChars could not be reached.
func ReduceDeterministically[M any](messages []M, targetChars int, ad Adapter[M], noticeFn func(omitted int) string) ([]M, ContextReduction, bool) {
	var r ContextReduction
	if ad.TurnStart == nil || ad.Pinned == nil || ad.Note == nil || ad.Size == nil || targetChars <= 0 {
		return messages, r, false
	}
	if noticeFn == nil {
		noticeFn = OmittedHistoryNotice
	}
	r.CharsBefore = ad.Size(messages)
	current := messages
	if ad.ClearOldToolResults != nil {
		current = ad.ClearOldToolResults(messages)
	}
	r.CharsAfter = ad.Size(current)
	if r.CharsAfter > targetChars {
		sizes := make([]int, len(current))
		for i := range current {
			sizes[i] = ad.Size(current[i : i+1])
		}
		suffix := make([]int, len(current)+1)
		for i := len(current) - 1; i >= 0; i-- {
			suffix[i] = suffix[i+1] + sizes[i]
		}
		additive := r.CharsAfter == suffix[0]

		var pinned []M
		var pinnedIndices []int
		pinnedChars := 0
		var best []M
		bestCut := -1
		var bestPinnedIndices []int
		bestChars := r.CharsAfter
		for i := range current {
			if i > len(pinned) && ad.TurnStart(current[i]) {
				omitted := i - len(pinned)
				note := ad.Note(noticeFn(omitted))
				bestCut = i
				bestPinnedIndices = slices.Clone(pinnedIndices)
				if additive {
					candChars := pinnedChars + ad.Size([]M{note}) + suffix[i]
					bestChars = candChars
					if candChars <= targetChars {
						break
					}
				} else {
					cand := make([]M, 0, len(pinned)+1+len(current)-i)
					cand = append(cand, pinned...)
					cand = append(cand, note)
					cand = append(cand, current[i:]...)
					candChars := ad.Size(cand)
					best = cand
					bestChars = candChars
					if candChars <= targetChars {
						break
					}
				}
			}
			if ad.Pinned(i, current[i]) {
				pinned = append(pinned, current[i])
				pinnedIndices = append(pinnedIndices, i)
				pinnedChars += sizes[i]
			}
		}
		if bestCut > 0 {
			r.Cut = bestCut
			r.Pinned = len(bestPinnedIndices)
			r.PinnedIndices = bestPinnedIndices
			r.Omitted = bestCut - r.Pinned
			if additive {
				out := make([]M, 0, r.Pinned+1+len(current)-bestCut)
				for _, idx := range bestPinnedIndices {
					out = append(out, current[idx])
				}
				out = append(out, ad.Note(noticeFn(r.Omitted)))
				current = append(out, current[bestCut:]...)
				r.CharsAfter = ad.Size(current)
			} else {
				current = best
				r.CharsAfter = bestChars
			}
		}
	}
	r.Reduced = r.CharsAfter < r.CharsBefore
	r.FitsTarget = r.CharsAfter <= targetChars
	return current, r, r.Reduced && r.FitsTarget
}

// SummarizeContextSnapshot bounds each distiller call by chunking transcripts
// up to maxChunks chunks of chunkRunes runes.
func SummarizeContextSnapshot(ctx context.Context, compactor TurnSummarizer, transcript string, chunkRunes, maxChunks int) (string, error) {
	if snapshot, ok := compactor.(SnapshotSummarizer); ok {
		return snapshot.SummarizeSnapshot(ctx, transcript)
	}
	if chunkRunes <= 0 {
		chunkRunes = DefaultFoldChunkRunes
	}
	if maxChunks <= 0 {
		maxChunks = DefaultMaxFoldChunks
	}
	for range 4 {
		if !FoldFeasible(transcript, chunkRunes, maxChunks) {
			return "", ErrFoldTooLarge
		}
		runes := []rune(transcript)
		if len(runes) <= chunkRunes {
			return compactor.SummarizeTurn(ctx, transcript)
		}
		var summaries strings.Builder
		for start := 0; start < len(runes); start += chunkRunes {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			summary, err := compactor.SummarizeTurn(ctx, string(runes[start:min(start+chunkRunes, len(runes))]))
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(summary) == "" {
				return "", fmt.Errorf("empty context chunk summary")
			}
			fmt.Fprintf(&summaries, "Chronological segment %d:\n%s\n", start/chunkRunes+1, summary)
		}
		transcript = summaries.String()
	}
	return "", fmt.Errorf("context summary did not converge")
}

// EmergencyConfig tunes lossy emergency compaction and deterministic emergency
// recovery.
type EmergencyConfig struct {
	LossyMaxChars            int
	DirectLossyChars         int
	DeterministicMaxChars    int
	FoldChunkRunes           int
	MaxFoldChunks            int
	Notice                   string
	IsContextRejection       func(error) bool
	IsDeterministicEligible  func(error) bool
}

func (c EmergencyConfig) withDefaults() EmergencyConfig {
	if c.LossyMaxChars <= 0 {
		c.LossyMaxChars = DefaultLossyEmergencyMaxChars
	}
	if c.DirectLossyChars <= 0 {
		c.DirectLossyChars = DefaultDirectLossyEmergencyChars
	}
	if c.DeterministicMaxChars <= 0 {
		c.DeterministicMaxChars = DefaultDeterministicEmergencyMaxChars
	}
	if c.FoldChunkRunes <= 0 {
		c.FoldChunkRunes = DefaultFoldChunkRunes
	}
	if c.MaxFoldChunks <= 0 {
		c.MaxFoldChunks = DefaultMaxFoldChunks
	}
	if c.Notice == "" {
		c.Notice = DefaultLossyCompactionNotice
	}
	return c
}

// EmergencyCandidates prepares at most four strictly shrinking snapshots of
// atomic segments with pinned messages and prior summaries preserved.
func EmergencyCandidates[M any](messages []M, ad Adapter[M], cfg EmergencyConfig) []string {
	cfg = cfg.withDefaults()
	if ad.Segments == nil || ad.IsSummary == nil || ad.Retain == nil {
		return nil
	}
	raw, err := marshalMessagesJSON(messages, ad.MarshalMessage)
	if err != nil {
		return nil
	}
	marshalOne := ad.MarshalMessage
	if marshalOne == nil {
		marshalOne = func(m M) (json.RawMessage, error) {
			b, e := json.Marshal(m)
			return json.RawMessage(b), e
		}
	}
	pinned := make(map[string]bool)
	for _, m := range ad.Retain(messages) {
		b, mErr := marshalOne(m)
		if mErr != nil {
			return nil
		}
		pinned[string(b)] = true
	}
	segments := ad.Segments(messages, 0)
	parts := make([]json.RawMessage, len(messages))
	keep := make([]bool, len(segments))
	for i, m := range messages {
		b, mErr := marshalOne(m)
		if mErr != nil {
			return nil
		}
		parts[i] = b
	}
	for i, seg := range segments {
		for j := seg.Start; j < seg.End; j++ {
			if pinned[string(parts[j])] || ad.IsSummary(messages[j]) {
				keep[i] = true
			}
		}
	}
	render := func(selected []bool) string {
		out := make([]json.RawMessage, 0, len(messages))
		for i, seg := range segments {
			if selected[i] {
				out = append(out, parts[seg.Start:seg.End]...)
			}
		}
		b, mErr := json.Marshal(out)
		if mErr != nil {
			return ""
		}
		return fmt.Sprintf("%s\nOmitted messages: %d of %d. Retained messages follow in original order:\n%s", cfg.Notice, len(messages)-len(out), len(messages), b)
	}
	var candidates []string
	rawRunes := utf8.RuneCount(raw)
	previous := rawRunes
	for budget, attempt := min(cfg.LossyMaxChars, rawRunes/2), 0; attempt < 4 && budget >= 512; budget, attempt = budget/2, attempt+1 {
		selected := slices.Clone(keep)
		used := utf8.RuneCountInString(render(selected))
		if used > budget {
			break
		}
		for i := len(segments) - 1; i >= 0; i-- {
			if selected[i] {
				continue
			}
			cost := 0
			for j := segments[i].Start; j < segments[i].End; j++ {
				cost += utf8.RuneCount(parts[j]) + 1
			}
			if used+cost <= budget {
				selected[i] = true
				used += cost
			}
		}
		candidate := render(selected)
		candRunes := utf8.RuneCountInString(candidate)
		if candRunes < previous {
			candidates = append(candidates, candidate)
			previous = candRunes
		}
	}
	return candidates
}

// SummarizeEmergency summarizes transcript, falling back through strictly
// shrinking lossy candidates when the transcript is huge or the summarizer
// rejects the context size.
func SummarizeEmergency(ctx context.Context, compactor TurnSummarizer, transcript string, candidates []string, cfg EmergencyConfig) (string, error) {
	cfg = cfg.withDefaults()
	if utf8.RuneCountInString(transcript) > cfg.DirectLossyChars && len(candidates) > 0 {
		return summarizeEmergencyCandidates(ctx, compactor, candidates, cfg)
	}
	summary, err := SummarizeContextSnapshot(ctx, compactor, transcript, cfg.FoldChunkRunes, cfg.MaxFoldChunks)
	if err == nil {
		return summary, nil
	}
	if cfg.IsContextRejection == nil || !cfg.IsContextRejection(err) {
		return "", err
	}
	if len(candidates) == 0 {
		return "", err
	}
	return summarizeEmergencyCandidates(ctx, compactor, candidates, cfg)
}

func summarizeEmergencyCandidates(ctx context.Context, compactor TurnSummarizer, candidates []string, cfg EmergencyConfig) (string, error) {
	if len(candidates) == 0 {
		return "", ErrFoldTooLarge
	}
	var (
		summary string
		err     error
	)
	for i, candidate := range candidates {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if i > 0 && cfg.IsContextRejection != nil && !cfg.IsContextRejection(err) {
			return "", err
		}
		summary, err = compactor.SummarizeTurn(ctx, candidate)
		if err == nil {
			if strings.TrimSpace(summary) == "" {
				return "", ErrEmptyEmergencyContextSummary
			}
			return cfg.Notice + "\n\n" + summary, nil
		}
	}
	return "", err
}

// DeterministicEmergencyRecovery is the last-resort no-model recovery when the
// emergency summarizer is unavailable: retain only pinned/latest messages plus
// an explicit disclosure note, provided the result is strictly smaller and
// within DeterministicMaxChars.
func DeterministicEmergencyRecovery[M any](messages []M, ad Adapter[M], cfg EmergencyConfig) []M {
	cfg = cfg.withDefaults()
	if ad.Retain == nil || ad.Note == nil || ad.Size == nil {
		return nil
	}
	retained := slices.Clone(ad.Retain(messages))
	if len(retained) == 0 {
		return nil
	}
	fallback := append(retained, ad.Note(cfg.Notice+"\n\nThe emergency summarizer was unavailable, so only immutable instructions and the latest user request were retained."))
	if ad.Size(fallback) >= ad.Size(messages) || ad.Size(fallback) > cfg.DeterministicMaxChars {
		return nil
	}
	return fallback
}

// RecoverContextOnce performs a single bounded emergency recovery pass (folding
// the full transcript, trying lossy candidates, and falling back to
// deterministic emergency recovery when eligible).
func RecoverContextOnce[M any](ctx context.Context, attempted *bool, state *AsyncCompactor[M], messages []M, turn int, opts AsyncOptions[M], cfg EmergencyConfig) ([]M, bool) {
	cfg = cfg.withDefaults()
	if *attempted || opts.Compactor == nil || ctx.Err() != nil {
		return messages, false
	}
	*attempted = true
	state.Close()
	state.lastFoldErr = nil
	state.lastReduction = ContextReduction{}
	opts.Adapter.Boundary = func(m []M) int { return len(m) }
	// Emergency recovery has its own deterministic fallback below, tuned for a
	// provider rejection rather than a partial budget reduction.
	opts.Adapter.TurnStart = nil
	opts.Adapter.ClearOldToolResults = nil
	candidates := EmergencyCandidates(messages, opts.Adapter, cfg)
	opts.Adapter.Summarize = func(sctx context.Context, compactor TurnSummarizer, transcript string) (string, error) {
		return SummarizeEmergency(sctx, compactor, transcript, candidates, cfg)
	}
	// Ensure the synthetic 1/1 budget always triggers a synchronous blocking
	// fold regardless of the caller's BlockingRatio/ProactiveRatio settings.
	opts.Config.ProactiveRatio = 1
	opts.Config.BlockingRatio = 1
	next, changed, err := state.Step(ctx, messages, BudgetCheck{InputBudgetChars: 1, EstimatedInputChars: 1}, turn, opts)
	foldErr := state.lastFoldErr
	recovered := changed && err == nil && (foldErr == nil || state.lastReduction.FitsTarget)
	if !recovered && ctx.Err() == nil && foldErr != nil && !errors.Is(foldErr, ErrEmptyEmergencyContextSummary) && (cfg.IsDeterministicEligible == nil || cfg.IsDeterministicEligible(foldErr)) {
		if fallback := DeterministicEmergencyRecovery(messages, opts.Adapter, cfg); fallback != nil {
			if opts.Emit != nil && opts.Adapter.Size != nil {
				opts.Emit(TurnEvent{Phase: PhaseCompleted, Stage: StageFold, Turn: turn, FoldedMessages: len(messages), CharsBefore: opts.Adapter.Size(messages), CharsAfter: opts.Adapter.Size(fallback)})
			}
			return fallback, true
		}
	}
	return next, recovered
}
