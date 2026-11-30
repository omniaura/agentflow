package aftool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
)

// DeliveryState tracks the five per-turn delivery outcomes for a canonical
// (toolName, canonicalJSON(arguments)) call identity.
type DeliveryState string

const (
	// StateCompleted means the tool ran and completed normally.
	StateCompleted DeliveryState = "completed"
	// StateDeliveryUnknown means the request may have reached the remote
	// service before a timeout, connection drop, or 5xx error; mutating calls
	// must not be silently retried.
	StateDeliveryUnknown DeliveryState = "delivery_unknown"
	// StateDeliveredFailed means the remote service received the call and
	// reported an error (for example HTTP 4xx or an application error).
	StateDeliveredFailed DeliveryState = "delivered_failed"
	// StateNotDelivered means the call failed locally before bytes reached the
	// remote service (for example invalid JSON arguments or dial/DNS failure).
	StateNotDelivered DeliveryState = "not_delivered"
	// StateBlocked means execution was withheld before dispatch (for example
	// by a revocation policy or pending approval gate).
	StateBlocked DeliveryState = "blocked"
)

// Ledger is a concurrency-safe, per-turn mutation-aware tool idempotency
// ledger shared across all rounds (and concurrent tool goroutines) within one
// agent turn.
//
// Invariants:
//   - Changes increments monotonically whenever a non-read tool finishes with
//     StateCompleted or StateDeliveryUnknown.
//   - Non-read calls that already completed or ended with StateDeliveryUnknown
//     are blocked with an explicit non-fatal guidance note and arm a one-shot
//     override valid only in a later round (after NextRound). Sending the
//     identical call in a subsequent round executes once via that override so
//     intentional user-requested repeats still work, while concurrent duplicate
//     calls within the same round can never consume each other's override.
//   - Concurrent duplicate non-read calls in the same batch are blocked while
//     the first call is still in flight (without arming the one-shot override).
//   - Read calls that completed with no intervening mutation
//     (readAfter[key] == changes) and no in-flight write are deduplicated with
//     a clear note; once any non-read increments changes, subsequent identical
//     reads execute fresh.
type Ledger struct {
	mu         sync.Mutex
	round      int
	changes    int
	sent       map[string]DeliveryState
	writeSent  map[string]DeliveryState
	readAfter  map[string]int
	notedRound map[string]int
	inFlight   map[string]int
}

// NewLedger returns an empty per-turn tool idempotency Ledger starting at
// round 1.
func NewLedger() *Ledger {
	return &Ledger{
		round:      1,
		sent:       make(map[string]DeliveryState),
		writeSent:  make(map[string]DeliveryState),
		readAfter:  make(map[string]int),
		notedRound: make(map[string]int),
		inFlight:   make(map[string]int),
	}
}

// NextRound advances the ledger's round counter before a new model-emitted
// tool batch begins. One-shot repeat-write overrides armed in an earlier round
// become usable only after NextRound so concurrent duplicates inside one batch
// cannot consume each other's override before the model sees the guidance note.
//
// Precondition: callers must invoke NextRound only at batch boundaries after
// every Begin call for the preceding batch has started (for example in
// afagent.Loop.BeforeTools).
func (l *Ledger) NextRound() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.round++
	l.mu.Unlock()
}

// Reservation captures the state acquired when a tool call enters Ledger.Begin
// so Finish can release in-flight slots and bind read cache entries to the
// mutation counter observed before the read began.
type Reservation struct {
	Key          string
	Note         string
	IsRead       bool
	Blocked      bool
	startChanges int
	inFlightHeld bool
}

// CanonicalJSON normalizes a JSON argument payload into a deterministic
// compact string with lexicographically sorted object keys at every nesting
// level, preserving exact numeric tokens via json.Number. Empty or whitespace
// inputs normalize to "{}". Malformed JSON falls back to the trimmed raw input.
func CanonicalJSON(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return "{}"
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return trimmed
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return trimmed
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return trimmed
	}
	return string(encoded)
}

// CallKey returns the canonical ledger identity for a tool call.
func CallKey(toolName, arguments string) string {
	return toolName + "\x00" + CanonicalJSON(arguments)
}

// Begin checks whether a tool call should proceed or be blocked by the ledger,
// reserving an in-flight slot for non-read calls.
func (l *Ledger) Begin(toolName, arguments string, isRead bool) Reservation {
	if l == nil {
		return Reservation{IsRead: isRead}
	}
	key := CallKey(toolName, arguments)

	l.mu.Lock()
	defer l.mu.Unlock()

	if !isRead {
		if l.inFlight[key] > 0 {
			return Reservation{
				Key:     key,
				IsRead:  false,
				Blocked: true,
				Note:    "Blocked duplicate " + toolName + " call: an identical call with the same arguments is already executing in this turn. Wait for its result instead of firing it twice.",
			}
		}
		if prev, ok := l.writeSent[key]; ok && (prev == StateCompleted || prev == StateDeliveryUnknown) {
			if armedRound, armed := l.notedRound[key]; armed && armedRound < l.round {
				delete(l.notedRound, key)
				l.inFlight[key]++
				return Reservation{
					Key:          key,
					IsRead:       false,
					startChanges: l.changes,
					inFlightHeld: true,
				}
			}
			if _, armed := l.notedRound[key]; !armed {
				l.notedRound[key] = l.round
			}
			return Reservation{
				Key:     key,
				IsRead:  false,
				Blocked: true,
				Note:    duplicateWriteNote(toolName, prev),
			}
		}
		l.inFlight[key]++
		return Reservation{
			Key:          key,
			IsRead:       false,
			startChanges: l.changes,
			inFlightHeld: true,
		}
	}

	if lastChanges, hasRead := l.readAfter[key]; hasRead && lastChanges == l.changes && len(l.inFlight) == 0 {
		return Reservation{
			Key:     key,
			IsRead:  true,
			Blocked: true,
			Note:    "Skipped duplicate read of " + toolName + ": this exact read call already completed earlier in this turn with no intervening state changes. Reuse the earlier tool result instead of repeating the same read.",
		}
	}

	return Reservation{
		Key:          key,
		IsRead:       true,
		startChanges: l.changes,
	}
}

// Finish records the delivery outcome of a reserved call, updating Changes for
// non-read completions/unknown outcomes and readAfter for cacheable reads.
func (l *Ledger) Finish(res Reservation, state DeliveryState, cacheableRead bool) {
	if l == nil || res.Blocked || res.Key == "" {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if res.inFlightHeld {
		if count := l.inFlight[res.Key]; count <= 1 {
			delete(l.inFlight, res.Key)
		} else {
			l.inFlight[res.Key] = count - 1
		}
	}

	switch state {
	case StateCompleted, StateDeliveryUnknown:
		if !res.IsRead {
			l.writeSent[res.Key] = state
			l.sent[res.Key] = state
			delete(l.notedRound, res.Key)
			l.changes++
		} else {
			if prev, ok := l.writeSent[res.Key]; !ok || (prev != StateCompleted && prev != StateDeliveryUnknown) {
				l.sent[res.Key] = state
			}
			if state == StateCompleted && res.startChanges == l.changes {
				if cacheableRead {
					l.readAfter[res.Key] = res.startChanges
				} else {
					delete(l.readAfter, res.Key)
				}
			}
		}
	case StateDeliveredFailed, StateNotDelivered, StateBlocked:
		// Never downgrade an earlier completed or delivery_unknown record if a
		// later intentional override attempt failed before completing.
		if !res.IsRead {
			if prev, ok := l.writeSent[res.Key]; !ok || (prev != StateCompleted && prev != StateDeliveryUnknown) {
				l.writeSent[res.Key] = state
			}
		}
		if prev, ok := l.sent[res.Key]; !ok || (prev != StateCompleted && prev != StateDeliveryUnknown) {
			l.sent[res.Key] = state
		}
	}
}

// RecordOutcome records a pre-dispatch rejection (StateNotDelivered or
// StateBlocked) without acquiring an in-flight slot and without incrementing
// Changes. Earlier StateCompleted or StateDeliveryUnknown records for the same
// key are never downgraded.
func (l *Ledger) RecordOutcome(toolName, arguments string, state DeliveryState) {
	if l == nil || toolName == "" {
		return
	}
	if state != StateNotDelivered && state != StateBlocked {
		return
	}
	key := CallKey(toolName, arguments)
	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.sent[key]; !ok || (prev != StateCompleted && prev != StateDeliveryUnknown) {
		l.sent[key] = state
	}
}

// RecordBlocked records that a tool call was blocked before execution without
// incrementing Changes or downgrading an earlier completed or delivery_unknown
// outcome.
func (l *Ledger) RecordBlocked(toolName, arguments string) {
	l.RecordOutcome(toolName, arguments, StateBlocked)
}

// Changes returns the current monotonic mutation counter.
func (l *Ledger) Changes() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changes
}

// State returns the last recorded delivery state for a canonical call key.
func (l *Ledger) State(toolName, arguments string) (DeliveryState, bool) {
	if l == nil {
		return "", false
	}
	key := CallKey(toolName, arguments)
	l.mu.Lock()
	defer l.mu.Unlock()
	state, ok := l.sent[key]
	return state, ok
}

func duplicateWriteNote(toolName string, prev DeliveryState) string {
	if prev == StateDeliveryUnknown {
		return "Blocked repeat of " + toolName + ": this exact call was already sent earlier in this turn and its delivery outcome is unknown (it may have already taken effect on the remote service). Verify the current state or inform the user before retrying; send the identical call once more only if an intentional repeat is explicitly required."
	}
	return "Blocked repeat of " + toolName + ": this exact call already completed earlier in this turn. Do not repeat side-effecting calls unless the user explicitly asked for a duplicate; send the identical call once more only if an intentional repeat is explicitly required."
}

// ClassifyError maps a Go execution error to a DeliveryState, separating
// pre-send dial/connect/argument failures (StateNotDelivered, safe to retry)
// from post-send timeouts, connection drops, and 5xx responses
// (StateDeliveryUnknown, never silently retried on writes).
func ClassifyError(err error) DeliveryState {
	if err == nil {
		return StateCompleted
	}

	var unknown interface {
		error
		OutcomeUnknown() bool
	}
	if errors.As(err, &unknown) && unknown.OutcomeUnknown() {
		return StateDeliveryUnknown
	}

	var invalidArgs *InvalidArgumentsError
	if errors.As(err, &invalidArgs) {
		return StateNotDelivered
	}
	var argsErr *ArgsError
	if errors.As(err, &argsErr) {
		if argsErr != nil && argsErr.What == "output" {
			return StateDeliveredFailed
		}
		return StateNotDelivered
	}

	var reported interface {
		error
		ToolReported() bool
	}
	if errors.As(err, &reported) && reported.ToolReported() {
		return StateDeliveredFailed
	}

	var statusErr interface {
		error
		StatusCode() int
	}
	if errors.As(err, &statusErr) {
		if code := statusErr.StatusCode(); code >= http.StatusInternalServerError && code != http.StatusNotImplemented {
			return StateDeliveryUnknown
		}
		if statusErr.StatusCode() > 0 {
			return StateDeliveredFailed
		}
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return StateNotDelivered
	}
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) {
		return StateNotDelivered
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "dial" ||
			errors.Is(opErr, syscall.ECONNREFUSED) ||
			errors.Is(opErr, syscall.EHOSTUNREACH) ||
			errors.Is(opErr, syscall.ENETUNREACH) ||
			errors.Is(opErr, syscall.EADDRNOTAVAIL) {
			return StateNotDelivered
		}
		return StateDeliveryUnknown
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) {
		return StateNotDelivered
	}
	var tlsRecordErr tls.RecordHeaderError
	if errors.As(err, &tlsRecordErr) {
		return StateNotDelivered
	}
	var unknownAuthErr x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthErr) {
		return StateNotDelivered
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return StateNotDelivered
	}
	var certInvalidErr x509.CertificateInvalidError
	if errors.As(err, &certInvalidErr) {
		return StateNotDelivered
	}

	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return StateDeliveryUnknown
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return StateDeliveryUnknown
	}

	return StateDeliveredFailed
}

// ClassifyErrorText derives a DeliveryState from a tool result error message
// string when the error was returned inline in a tool response payload.
func ClassifyErrorText(msg string) DeliveryState {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "network is unreachable") ||
		strings.Contains(lower, "host is unreachable") ||
		strings.Contains(lower, "invalid tool arguments") ||
		strings.Contains(lower, "were cut off before they were complete") ||
		strings.Contains(lower, "nan or infinity") {
		return StateNotDelivered
	}
	if strings.Contains(lower, "outcome unknown") ||
		strings.Contains(lower, "outcome is unknown") ||
		strings.Contains(lower, "context deadline exceeded") ||
		strings.Contains(lower, "i/o timeout") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "bad gateway") ||
		strings.Contains(lower, "service unavailable") ||
		strings.Contains(lower, "gateway timeout") ||
		hasInlineDeliveryUnknownHTTPStatus(lower) ||
		strings.Contains(lower, "unexpected eof") {
		return StateDeliveryUnknown
	}
	return StateDeliveredFailed
}

// hasInlineDeliveryUnknownHTTPStatus reports whether lower contains "status N"
// where N is a complete HTTP 5xx code other than 501 Not Implemented (matching
// ClassifyError's StatusCode rule without matching longer numeric codes such as
// "status 5001").
func hasInlineDeliveryUnknownHTTPStatus(lower string) bool {
	const prefix = "status "
	for start := 0; start < len(lower); {
		idx := strings.Index(lower[start:], prefix)
		if idx < 0 {
			return false
		}
		pos := start + idx + len(prefix)
		numStart := pos
		for pos < len(lower) && lower[pos] >= '0' && lower[pos] <= '9' {
			pos++
		}
		if pos-numStart == 3 {
			code := int(lower[numStart]-'0')*100 + int(lower[numStart+1]-'0')*10 + int(lower[numStart+2]-'0')
			if code >= http.StatusInternalServerError && code < 600 && code != http.StatusNotImplemented {
				return true
			}
		}
		start = max(pos, numStart+1)
	}
	return false
}

// ResultErrorMessage extracts an inline error message from a JSON tool result
// object whose "error" field is a non-empty string, true, non-empty object, or
// non-empty array.
func ResultErrorMessage(output string) (string, bool) {
	out := strings.TrimSpace(output)
	if !strings.HasPrefix(out, "{") {
		return "", false
	}
	var env struct {
		Message json.RawMessage `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Error) == 0 {
		return "", false
	}
	var topMsg string
	if len(env.Message) > 0 {
		_ = json.Unmarshal(env.Message, &topMsg)
	}
	var errStr string
	if json.Unmarshal(env.Error, &errStr) == nil && errStr != "" {
		return errStr, true
	}
	var errBool bool
	if json.Unmarshal(env.Error, &errBool) == nil && errBool {
		return topMsg, true
	}
	errorJSON := strings.TrimSpace(string(env.Error))
	var errObj map[string]json.RawMessage
	if json.Unmarshal(env.Error, &errObj) == nil && len(errObj) > 0 {
		msg := topMsg
		if msg == "" {
			if rawNested, ok := errObj["message"]; ok {
				_ = json.Unmarshal(rawNested, &msg)
			}
		}
		if msg == "" {
			msg = "tool reported an error: " + errorJSON
		}
		return msg, true
	}
	var errArr []json.RawMessage
	if json.Unmarshal(env.Error, &errArr) == nil && len(errArr) > 0 {
		if topMsg == "" {
			return "tool reported an error: " + errorJSON, true
		}
		return topMsg, true
	}
	return "", false
}

// IsInProgressJSON reports whether a JSON tool result indicates an active
// in-progress operation whose status may legitimately be polled again without
// an intervening write.
func IsInProgressJSON(output string) bool {
	out := strings.TrimSpace(output)
	if !strings.HasPrefix(out, "{") {
		return false
	}
	var env struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(env.Status)) {
	case "queued", "pending", "running", "in_progress", "processing", "awaiting_approval", "awaiting_confirmation":
		return true
	default:
		return false
	}
}
