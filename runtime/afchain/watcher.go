package afchain

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// FeedType names one of the five supported chain alert feeds.
type FeedType string

const (
	FeedWhaleFlow     FeedType = "whale_flow"
	FeedRotation      FeedType = "rotation"
	FeedCapitalPulse  FeedType = "capital_pulse"
	FeedReleaseImpact FeedType = "release_impact"
	FeedOwnerActivity FeedType = "owner_activity"
)

// ValidFeedType reports whether ft is a recognized feed type.
func ValidFeedType(ft FeedType) bool {
	switch ft {
	case FeedWhaleFlow, FeedRotation, FeedCapitalPulse, FeedReleaseImpact, FeedOwnerActivity:
		return true
	default:
		return false
	}
}

// Audience controls who may receive alerts emitted by a watcher.
type Audience string

const (
	AudienceOwnerOnly Audience = "owner_only"
	AudienceTeam      Audience = "team"
	AudienceChannel   Audience = "channel"
)

// ValidAudience reports whether a is a supported privacy audience.
func ValidAudience(a Audience) bool {
	switch a {
	case AudienceOwnerOnly, AudienceTeam, AudienceChannel:
		return true
	default:
		return false
	}
}

// WatcherStatus represents the lifecycle state of a durable chain watcher.
type WatcherStatus string

const (
	WatcherActive   WatcherStatus = "active"
	WatcherPaused   WatcherStatus = "paused"
	WatcherDegraded WatcherStatus = "degraded"
)

// AuthModeInternalBus indicates delivery uses the platform's authenticated
// internal message bus with zero user-pasted webhook secrets.
const AuthModeInternalBus = "internal_bus"

// WatcherSpec is the declarative specification for a durable chat-managed watcher.
type WatcherSpec struct {
	ID                string        `json:"id"`
	OwnerID           string        `json:"owner_id"`
	Chain             ChainID       `json:"chain"`
	FeedType          FeedType      `json:"feed_type"`
	Audience          Audience      `json:"audience"`
	MarketFilter      []string      `json:"market_filter,omitempty"`
	ActorFilter       []string      `json:"actor_filter,omitempty"`
	QuietStartHour    int           `json:"quiet_start_hour"`
	QuietEndHour      int           `json:"quiet_end_hour"`
	Timezone          string        `json:"timezone"`
	RotationWindowSec int64         `json:"rotation_window_sec"`
	RollingWindowSec  int64         `json:"rolling_window_sec"`
	RollingThreshold  float64       `json:"rolling_threshold"`
	DustFloor         float64       `json:"dust_floor"`
	CooldownSec       int64         `json:"cooldown_sec"`
	DigestCron        string        `json:"digest_cron,omitempty"`
	AuthMode          string        `json:"auth_mode"`
	Status            WatcherStatus `json:"status"`
}

// NormalizeAndValidate fills safe defaults and verifies every invariant.
func (s *WatcherSpec) NormalizeAndValidate() error {
	if s == nil {
		return fmt.Errorf("%w: nil spec", ErrInvalidWatcher)
	}
	s.Chain = NormalizeChainID(string(s.Chain))
	if s.Chain == "" {
		return fmt.Errorf("%w: chain is required", ErrInvalidWatcher)
	}
	if strings.TrimSpace(s.OwnerID) == "" {
		return fmt.Errorf("%w: owner_id is required", ErrInvalidWatcher)
	}
	if !ValidFeedType(s.FeedType) {
		return fmt.Errorf("%w: unsupported feed_type %q", ErrInvalidWatcher, s.FeedType)
	}
	if s.Audience == "" {
		s.Audience = AudienceOwnerOnly
	}
	if !ValidAudience(s.Audience) {
		return fmt.Errorf("%w: unsupported audience %q", ErrInvalidWatcher, s.Audience)
	}
	if s.QuietStartHour < 0 || s.QuietStartHour > 23 || s.QuietEndHour < 0 || s.QuietEndHour > 23 {
		return fmt.Errorf("%w: quiet hours must be within 0..23", ErrInvalidWatcher)
	}
	if strings.TrimSpace(s.Timezone) == "" {
		s.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(s.Timezone); err != nil {
		return fmt.Errorf("%w: invalid timezone %q", ErrInvalidWatcher, s.Timezone)
	}
	if s.RotationWindowSec < 0 || s.RollingWindowSec < 0 || s.CooldownSec < 0 {
		return fmt.Errorf("%w: window and cooldown durations must be non-negative", ErrInvalidWatcher)
	}
	if math.IsNaN(s.RollingThreshold) || math.IsInf(s.RollingThreshold, 0) || s.RollingThreshold < 0 ||
		math.IsNaN(s.DustFloor) || math.IsInf(s.DustFloor, 0) || s.DustFloor < 0 {
		return fmt.Errorf("%w: threshold and dust floor must be finite and non-negative", ErrInvalidWatcher)
	}
	if s.AuthMode == "" {
		s.AuthMode = AuthModeInternalBus
	}
	if s.AuthMode != AuthModeInternalBus {
		return fmt.Errorf("%w: unsupported auth_mode %q (user webhook secrets are disallowed)", ErrInvalidWatcher, s.AuthMode)
	}
	if s.Status == "" {
		s.Status = WatcherActive
	}
	switch s.Status {
	case WatcherActive, WatcherPaused, WatcherDegraded:
	default:
		return fmt.Errorf("%w: unsupported status %q", ErrInvalidWatcher, s.Status)
	}
	return nil
}

type actorKey struct {
	chain    ChainID
	actorRef string
}

// RotationMatch represents a matched outflow-to-inflow rotation across markets.
type RotationMatch struct {
	Chain      ChainID   `json:"chain"`
	ActorRef   string    `json:"actor_ref"`
	FromMarket string    `json:"from_market"`
	ToMarket   string    `json:"to_market"`
	Amount     float64   `json:"amount"`
	ElapsedSec int64     `json:"elapsed_sec"`
	MatchedAt  time.Time `json:"matched_at"`
}

// RotationMatcher pairs outflow events (such as unstakes) with subsequent
// inflow events (such as stakes) for the same actor across different markets
// within a configurable time window, preserving partial unmatched remainders.
type RotationMatcher struct {
	mu        sync.Mutex
	window    time.Duration
	pending   map[actorKey][]FlowEvent
	lastSweep time.Time
}

// NewRotationMatcher creates a RotationMatcher with the given time window.
func NewRotationMatcher(window time.Duration) *RotationMatcher {
	if window <= 0 {
		window = 15 * time.Minute
	}
	return &RotationMatcher{
		window:  window,
		pending: make(map[actorKey][]FlowEvent),
	}
}

// Observe inspects ev and returns zero or more matched rotations. Partial
// unstakes/outflows leave their unmatched remainder pending for later matches.
func (m *RotationMatcher) Observe(ev FlowEvent) []RotationMatch {
	if math.IsNaN(ev.Amount) || math.IsInf(ev.Amount, 0) || ev.Amount <= 0 || ev.ActorRef == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	key := actorKey{chain: NormalizeChainID(string(ev.Chain)), actorRef: ev.ActorRef}
	if m.lastSweep.IsZero() || ev.Timestamp.Sub(m.lastSweep) >= m.window {
		m.sweepExpiredLocked(ev.Timestamp)
		m.lastSweep = ev.Timestamp
	} else {
		m.pruneExpiredLocked(key, ev.Timestamp)
	}

	if ev.FlowType.IsOutflow() {
		m.pending[key] = append(m.pending[key], ev)
		return nil
	}
	if !ev.FlowType.IsInflow() {
		return nil
	}

	remaining := ev.Amount
	queue := m.pending[key]
	var matches []RotationMatch
	kept := queue[:0]
	for _, out := range queue {
		if remaining <= 0 || out.MarketID == ev.MarketID {
			kept = append(kept, out)
			continue
		}
		elapsed := ev.Timestamp.Sub(out.Timestamp)
		if elapsed < 0 || elapsed > m.window {
			kept = append(kept, out)
			continue
		}
		matched := out.Amount
		if remaining < matched {
			matched = remaining
		}
		matches = append(matches, RotationMatch{
			Chain:      NormalizeChainID(string(ev.Chain)),
			ActorRef:   ev.ActorRef,
			FromMarket: out.MarketID,
			ToMarket:   ev.MarketID,
			Amount:     matched,
			ElapsedSec: int64(elapsed / time.Second),
			MatchedAt:  ev.Timestamp.UTC(),
		})
		remaining -= matched
		if out.Amount-matched > 1e-9 {
			remOut := out
			remOut.Amount = out.Amount - matched
			kept = append(kept, remOut)
		}
	}
	if len(kept) == 0 {
		delete(m.pending, key)
	} else {
		m.pending[key] = kept
	}
	return matches
}

func (m *RotationMatcher) sweepExpiredLocked(now time.Time) {
	for k := range m.pending {
		m.pruneExpiredLocked(k, now)
	}
}

// PendingActorCount returns the number of actors with active pending outflows.
func (m *RotationMatcher) PendingActorCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending)
}

func (m *RotationMatcher) pruneExpiredLocked(key actorKey, now time.Time) {
	queue := m.pending[key]
	if len(queue) == 0 {
		return
	}
	cutoff := now.Add(-m.window)
	kept := queue[:0]
	for _, out := range queue {
		if !out.Timestamp.Before(cutoff) {
			kept = append(kept, out)
		}
	}
	if len(kept) == 0 {
		delete(m.pending, key)
	} else {
		m.pending[key] = kept
	}
}

type rollingPoint struct {
	ts     time.Time
	amount float64
}

// RollingThresholdTracker evaluates cumulative rolling-window volume per actor
// with dust-floor filtering and cooldown noise suppression.
type RollingThresholdTracker struct {
	mu        sync.Mutex
	window    time.Duration
	threshold float64
	dustFloor float64
	cooldown  time.Duration
	history   map[actorKey][]rollingPoint
	lastAlert map[actorKey]time.Time
	lastSweep time.Time
}

// NewRollingThresholdTracker creates a RollingThresholdTracker.
func NewRollingThresholdTracker(window time.Duration, threshold, dustFloor float64, cooldown time.Duration) *RollingThresholdTracker {
	if window <= 0 {
		window = time.Hour
	}
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 {
		threshold = 0
	}
	if math.IsNaN(dustFloor) || math.IsInf(dustFloor, 0) || dustFloor < 0 {
		dustFloor = 0
	}
	return &RollingThresholdTracker{
		window:    window,
		threshold: threshold,
		dustFloor: dustFloor,
		cooldown:  cooldown,
		history:   make(map[actorKey][]rollingPoint),
		lastAlert: make(map[actorKey]time.Time),
	}
}

// Observe records ev (ignoring non-finite amounts or amounts below dustFloor)
// and returns (rollingTotal, true) when the cumulative total within
// [ev.Timestamp-window, ev.Timestamp] crosses threshold outside cooldown.
func (t *RollingThresholdTracker) Observe(ev FlowEvent) (float64, bool) {
	if math.IsNaN(ev.Amount) || math.IsInf(ev.Amount, 0) || ev.Amount < t.dustFloor || ev.Amount <= 0 || ev.ActorRef == "" {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	key := actorKey{chain: NormalizeChainID(string(ev.Chain)), actorRef: ev.ActorRef}
	sweepInterval := t.window
	if t.cooldown > sweepInterval {
		sweepInterval = t.cooldown
	}
	if t.lastSweep.IsZero() || ev.Timestamp.Sub(t.lastSweep) >= sweepInterval {
		t.sweepIdleLocked(ev.Timestamp)
		t.lastSweep = ev.Timestamp
	}

	cutoff := ev.Timestamp.Add(-t.window)
	pts := t.history[key]
	kept := pts[:0]
	var total float64
	for _, p := range pts {
		if !p.ts.Before(cutoff) {
			kept = append(kept, p)
			if !p.ts.After(ev.Timestamp) {
				total += p.amount
			}
		}
	}
	kept = append(kept, rollingPoint{ts: ev.Timestamp, amount: ev.Amount})
	total += ev.Amount
	t.history[key] = kept

	if total < t.threshold {
		return total, false
	}
	if last, ok := t.lastAlert[key]; ok && t.cooldown > 0 && ev.Timestamp.Sub(last) < t.cooldown {
		return total, false
	}
	t.lastAlert[key] = ev.Timestamp
	return total, true
}

func (t *RollingThresholdTracker) sweepIdleLocked(now time.Time) {
	cutoff := now.Add(-t.window)
	for k, pts := range t.history {
		kept := pts[:0]
		for _, p := range pts {
			if !p.ts.Before(cutoff) {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			delete(t.history, k)
		} else {
			t.history[k] = kept
		}
	}
	for k, last := range t.lastAlert {
		if t.cooldown <= 0 || now.Sub(last) >= t.cooldown {
			delete(t.lastAlert, k)
		}
	}
}

// TrackedActorCount returns the number of actors currently retained in history.
func (t *RollingThresholdTracker) TrackedActorCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.history)
}

// Alert is a formatted chain alert ready for routing.
type Alert struct {
	ID                  string         `json:"id"`
	WatcherID           string         `json:"watcher_id"`
	Chain               ChainID        `json:"chain"`
	FeedType            FeedType       `json:"feed_type"`
	Audience            Audience       `json:"audience"`
	Summary             string         `json:"summary"`
	UrgentOwnerOverride bool           `json:"urgent_owner_override,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	Data                map[string]any `json:"data,omitempty"`
}

// RouteDecision describes how AlertRouter handled an alert.
type RouteDecision string

const (
	DecisionDispatched     RouteDecision = "dispatched"
	DecisionBuffered       RouteDecision = "buffered"
	DecisionBlockedPrivacy RouteDecision = "blocked_privacy"
)

// BufferedAlert pairs a quiet-hours buffered alert with its intended recipient.
type BufferedAlert struct {
	TargetRecipient string `json:"target_recipient"`
	Alert           Alert  `json:"alert"`
}

// MorningRoundup aggregates buffered quiet-hours alerts for a single recipient.
type MorningRoundup struct {
	WatcherID string   `json:"watcher_id"`
	Recipient string   `json:"recipient"`
	Count     int      `json:"count"`
	AlertIDs  []string `json:"alert_ids"`
	Alerts    []Alert  `json:"alerts"`
}

// defaultMaxPrivacyBlocks bounds retained privacy-block audit entries.
const defaultMaxPrivacyBlocks = 1000

// AlertRouter enforces per-audience privacy floors and timezone-aware quiet
// hours with urgent owner overrides and per-recipient morning roundups.
type AlertRouter struct {
	mu               sync.Mutex
	spec             WatcherSpec
	loc              *time.Location
	buffered         []BufferedAlert
	privacyBlocks    []BufferedAlert
	maxPrivacyBlocks int
}

// NewAlertRouter creates an AlertRouter for a validated WatcherSpec.
func NewAlertRouter(spec WatcherSpec) (*AlertRouter, error) {
	if err := spec.NormalizeAndValidate(); err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(spec.Timezone)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWatcher, err)
	}
	return &AlertRouter{spec: spec, loc: loc, maxPrivacyBlocks: defaultMaxPrivacyBlocks}, nil
}

// IsQuietAt reports whether t falls within the watcher's local quiet hours.
func (r *AlertRouter) IsQuietAt(t time.Time) bool {
	hour := t.In(r.loc).Hour()
	start := r.spec.QuietStartHour
	end := r.spec.QuietEndHour
	if start == end {
		return false
	}
	if start < end {
		return hour >= start && hour < end
	}
	return hour >= start || hour < end
}

func cloneAlert(a Alert) Alert {
	if a.Data != nil {
		a.Data = cloneAnyMap(a.Data)
	}
	return a
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneAnyMap(tv)
	case []any:
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = cloneAny(elem)
		}
		return cp
	default:
		return v
	}
}

// Route evaluates privacy and quiet-hours policies for alert sent to targetRecipient.
func (r *AlertRouter) Route(alert Alert, targetRecipient string, now time.Time) RouteDecision {
	r.mu.Lock()
	defer r.mu.Unlock()

	if (r.spec.Audience == AudienceOwnerOnly || alert.Audience == AudienceOwnerOnly) &&
		targetRecipient != r.spec.OwnerID {
		r.privacyBlocks = append(r.privacyBlocks, BufferedAlert{
			TargetRecipient: targetRecipient,
			Alert:           cloneAlert(alert),
		})
		limit := r.maxPrivacyBlocks
		if limit <= 0 {
			limit = defaultMaxPrivacyBlocks
		}
		if len(r.privacyBlocks) > limit {
			r.privacyBlocks = append([]BufferedAlert(nil), r.privacyBlocks[len(r.privacyBlocks)-limit:]...)
		}
		return DecisionBlockedPrivacy
	}

	canOverrideQuiet := alert.UrgentOwnerOverride && targetRecipient == r.spec.OwnerID
	if r.IsQuietAt(now) && !canOverrideQuiet {
		r.buffered = append(r.buffered, BufferedAlert{
			TargetRecipient: targetRecipient,
			Alert:           cloneAlert(alert),
		})
		return DecisionBuffered
	}

	return DecisionDispatched
}

// FlushMorningRoundup drains buffered quiet-hours alerts grouped by their
// original recipient, sorted deterministically by recipient.
func (r *AlertRouter) FlushMorningRoundup() []MorningRoundup {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buffered) == 0 {
		return nil
	}

	byRecipient := make(map[string][]Alert)
	for _, entry := range r.buffered {
		byRecipient[entry.TargetRecipient] = append(byRecipient[entry.TargetRecipient], entry.Alert)
	}
	r.buffered = nil

	recipients := make([]string, 0, len(byRecipient))
	for recipient := range byRecipient {
		recipients = append(recipients, recipient)
	}
	sort.Strings(recipients)

	out := make([]MorningRoundup, 0, len(recipients))
	for _, recipient := range recipients {
		alerts := byRecipient[recipient]
		ids := make([]string, len(alerts))
		for i, a := range alerts {
			ids[i] = a.ID
		}
		out = append(out, MorningRoundup{
			WatcherID: r.spec.ID,
			Recipient: recipient,
			Count:     len(alerts),
			AlertIDs:  ids,
			Alerts:    alerts,
		})
	}
	return out
}

// PrivacyBlocks returns a deep-copied snapshot of alerts rejected by owner_only privacy enforcement.
func (r *AlertRouter) PrivacyBlocks() []BufferedAlert {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]BufferedAlert, len(r.privacyBlocks))
	for i, b := range r.privacyBlocks {
		out[i] = BufferedAlert{
			TargetRecipient: b.TargetRecipient,
			Alert:           cloneAlert(b.Alert),
		}
	}
	return out
}

// DeadLetter records one failed alert delivery attempt.
type DeadLetter struct {
	AlertID    string    `json:"alert_id"`
	StatusCode int       `json:"status_code"`
	ErrorClass string    `json:"error_class,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
}

// DeliveryFailureAlert notifies the watcher owner when delivery degrades.
type DeliveryFailureAlert struct {
	OwnerID             string    `json:"owner_id"`
	WatcherID           string    `json:"watcher_id"`
	AlertID             string    `json:"alert_id"`
	StatusCode          int       `json:"status_code"`
	ErrorClass          string    `json:"error_class,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	UrgentOwnerOverride bool      `json:"urgent_owner_override"`
	RecordedAt          time.Time `json:"recorded_at"`
}

// DeliveryTracker detects HTTP 401/403 authentication errors and consecutive 5xx
// failures, bounds dead-letter retention, and emits at most one urgent owner
// alert per failure streak until a 2xx delivery confirms recovery.
type DeliveryTracker struct {
	mu                    sync.Mutex
	ownerID               string
	watcherID             string
	maxConsecutiveFailure int
	maxDeadLetters        int
	consecutiveFailures   int
	degraded              bool
	deadLetters           []DeadLetter
}

// NewDeliveryTracker creates a bounded DeliveryTracker.
func NewDeliveryTracker(ownerID, watcherID string, maxConsecutiveFailures, maxDeadLetters int) *DeliveryTracker {
	if maxConsecutiveFailures <= 0 {
		maxConsecutiveFailures = 3
	}
	if maxDeadLetters <= 0 {
		maxDeadLetters = 1000
	}
	return &DeliveryTracker{
		ownerID:               ownerID,
		watcherID:             watcherID,
		maxConsecutiveFailure: maxConsecutiveFailures,
		maxDeadLetters:        maxDeadLetters,
	}
}

// Record records a delivery outcome and returns a DeliveryFailureAlert when
// the watcher transitions into a degraded state.
func (d *DeliveryTracker) Record(alertID string, statusCode int, errClass string, now time.Time) (*DeliveryFailureAlert, bool) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if statusCode >= 200 && statusCode < 300 {
		d.consecutiveFailures = 0
		d.degraded = false
		return nil, false
	}

	d.deadLetters = append(d.deadLetters, DeadLetter{
		AlertID:    alertID,
		StatusCode: statusCode,
		ErrorClass: errClass,
		RecordedAt: now.UTC(),
	})
	if len(d.deadLetters) > d.maxDeadLetters {
		d.deadLetters = append([]DeadLetter(nil), d.deadLetters[len(d.deadLetters)-d.maxDeadLetters:]...)
	}

	isAuthErr := statusCode == 401 || statusCode == 403
	isServerOrTransportErr := statusCode >= 500 || statusCode <= 0
	if isServerOrTransportErr {
		d.consecutiveFailures++
	} else {
		d.consecutiveFailures = 0
	}

	if (isAuthErr || d.consecutiveFailures >= d.maxConsecutiveFailure) && !d.degraded {
		d.degraded = true
		return &DeliveryFailureAlert{
			OwnerID:             d.ownerID,
			WatcherID:           d.watcherID,
			AlertID:             alertID,
			StatusCode:          statusCode,
			ErrorClass:          errClass,
			ConsecutiveFailures: d.consecutiveFailures,
			UrgentOwnerOverride: true,
			RecordedAt:          now.UTC(),
		}, true
	}
	return nil, false
}

// DeadLetters returns a copy of retained dead-letter entries (newest last).
func (d *DeliveryTracker) DeadLetters() []DeadLetter {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DeadLetter, len(d.deadLetters))
	copy(out, d.deadLetters)
	return out
}

// Degraded reports whether the tracker is currently in a failed streak.
func (d *DeliveryTracker) Degraded() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.degraded
}
