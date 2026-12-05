// Package afrouter standardizes multi-implementation service routing for
// AgentFlow applications and Ditto services.
//
// Any service backed by a Go interface T with multiple interchangeable
// implementations (LLM providers, web search, residential proxies, sandboxes,
// speech/TTS, etc.) registers its concrete implementations on a Router[T].
// Ordering and enable/disable rules can be controlled dynamically at runtime
// via OrderResolver (e.g. a Backroom/Postgres control plane or MCP tool), while
// Router[T] handles circuit breaking, failover, health telemetry, and
// operational event emission (Slack alerts, workflow webhooks).
package afrouter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ErrNoAvailableProvider is returned when no enabled, registered provider is
// available to serve a request.
var ErrNoAvailableProvider = errors.New("afrouter: no available provider for service")

// EventType identifies lifecycle and failure events emitted by a Router.
type EventType string

const (
	EventFailure       EventType = "provider.failure"
	EventFailover      EventType = "provider.failover"
	EventCircuitOpened EventType = "provider.circuit_opened"
	EventRecovered     EventType = "provider.recovered"
	EventRouteChanged  EventType = "provider.route_changed"
)

// HealthStatus summarizes the live runtime health of a provider.
type HealthStatus string

const (
	HealthHealthy  HealthStatus = "healthy"
	HealthDegraded HealthStatus = "degraded"
	HealthTripped  HealthStatus = "tripped"
	HealthDisabled HealthStatus = "disabled"
)

const (
	defaultFailureThreshold = 3
	defaultCircuitCooldown  = 60 * time.Second
)

// ProviderRule describes the externally controlled ordering and enabled state
// of one provider implementation.
type ProviderRule struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName,omitempty"`
	Rank        int32  `json:"rank"`
	Enabled     bool   `json:"enabled"`
}

// ProviderHealth reports in-process health and circuit breaker state.
type ProviderHealth struct {
	LastFailureAt       time.Time    `json:"lastFailureAt,omitzero"`
	LastSuccessAt       time.Time    `json:"lastSuccessAt,omitzero"`
	CircuitOpenUntil    time.Time    `json:"circuitOpenUntil,omitzero"`
	ProviderID          string       `json:"providerId"`
	Status              HealthStatus `json:"status"`
	LastError           string       `json:"lastError,omitempty"`
	TotalSuccesses      int64        `json:"totalSuccesses"`
	TotalFailures       int64        `json:"totalFailures"`
	ConsecutiveFailures int          `json:"consecutiveFailures"`
}

// Event is an operational signal emitted on failure, failover, circuit state
// changes, recovery, or control-plane route updates.
type Event struct {
	OccurredAt time.Time       `json:"occurredAt"`
	Health     *ProviderHealth `json:"health,omitempty"`
	Type       EventType       `json:"event"`
	ServiceID  string          `json:"service"`
	ProviderID string          `json:"provider,omitempty"`
	FailoverTo string          `json:"failoverTo,omitempty"`
	Operation  string          `json:"operation,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// OrderResolver supplies live provider ordering for serviceID. Returning nil
// signals "no opinion" so the router falls back to registration order.
type OrderResolver interface {
	OrderedProviders(ctx context.Context, serviceID string) []ProviderRule
}

// EventEmitter receives operational router events without blocking callers.
type EventEmitter interface {
	Emit(ctx context.Context, ev Event)
}

// Entry pairs a registered provider ID with its concrete implementation.
type Entry[T any] struct {
	Impl        T
	ID          string
	DisplayName string
}

// Option configures a Router[T].
type Option[T any] func(*Router[T])

// WithDescription attaches operator-facing documentation for this routed service.
func WithDescription[T any](desc string) Option[T] {
	return func(r *Router[T]) { r.description = strings.TrimSpace(desc) }
}

// WithOrderResolver wires a live control-plane order resolver.
func WithOrderResolver[T any](resolver OrderResolver) Option[T] {
	return func(r *Router[T]) { r.resolver = resolver }
}

// WithEventEmitter attaches an operational event sink (webhooks, Slack, workflows).
func WithEventEmitter[T any](emitter EventEmitter) Option[T] {
	return func(r *Router[T]) { r.emitter = emitter }
}

// WithFailureThreshold sets consecutive failures required to open a circuit.
func WithFailureThreshold[T any](n int) Option[T] {
	return func(r *Router[T]) {
		if n > 0 {
			r.failureThreshold = n
		}
	}
}

// WithCircuitCooldown sets how long an open circuit stays bypassed before a probe.
func WithCircuitCooldown[T any](d time.Duration) Option[T] {
	return func(r *Router[T]) {
		if d > 0 {
			r.circuitCooldown = d
		}
	}
}

// WithRetryableClassifier decides whether an error is safe to fail over to the
// next provider. By default Router does not fail over automatically so
// non-idempotent operations (paid LLM calls, compute launches) are never
// double-executed unless the caller opts in with a retryability classifier.
func WithRetryableClassifier[T any](fn func(error) bool) Option[T] {
	return func(r *Router[T]) {
		if fn != nil {
			r.shouldFailover = fn
		}
	}
}

// WithProviderFaultClassifier decides whether an error should be counted
// against the provider's health and circuit breaker (return false for caller
// errors such as HTTP 400 invalid input or context-too-long so bad requests do
// not open the circuit for other callers).
func WithProviderFaultClassifier[T any](fn func(error) bool) Option[T] {
	return func(r *Router[T]) {
		if fn != nil {
			r.isProviderFault = fn
		}
	}
}

// WithClock overrides time.Now (for tests).
func WithClock[T any](fn func() time.Time) Option[T] {
	return func(r *Router[T]) {
		if fn != nil {
			r.now = fn
		}
	}
}

type healthRecord struct {
	lastFailureAt       time.Time
	lastSuccessAt       time.Time
	circuitOpenUntil    time.Time
	lastError           string
	totalSuccesses      int64
	totalFailures       int64
	consecutiveFailures int
}

// Router routes calls across multiple concrete implementations of interface T.
type Router[T any] struct {
	resolver         OrderResolver
	emitter          EventEmitter
	shouldFailover   func(error) bool
	isProviderFault  func(error) bool
	now              func() time.Time
	entries          map[string]Entry[T]
	health           map[string]*healthRecord
	serviceID        string
	displayName      string
	description      string
	order            []string
	lastRoute        []string
	lastLoadedIDs    []string
	failureThreshold int
	circuitCooldown  time.Duration
	mu               sync.RWMutex
	hasLastRoute     bool
	hasLoadedRules   bool
}

// New creates a Router for one logical service.
func New[T any](serviceID, displayName string, opts ...Option[T]) *Router[T] {
	id := strings.TrimSpace(serviceID)
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = id
	}
	r := &Router[T]{
		serviceID:        id,
		displayName:      name,
		entries:          make(map[string]Entry[T]),
		health:           make(map[string]*healthRecord),
		failureThreshold: defaultFailureThreshold,
		circuitCooldown:  defaultCircuitCooldown,
		shouldFailover:   func(error) bool { return false },
		isProviderFault: func(err error) bool {
			return err != nil && !errors.Is(err, context.Canceled)
		},
		now: time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Register adds a concrete provider implementation in default registration order.
func (r *Router[T]) Register(id, displayName string, impl T) *Router[T] {
	key := strings.ToLower(strings.TrimSpace(id))
	if key == "" {
		return r
	}
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = key
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.entries[key]; !exists {
		r.order = append(r.order, key)
		r.health[key] = &healthRecord{}
	}
	r.entries[key] = Entry[T]{ID: key, DisplayName: name, Impl: impl}
	return r
}

// RegisteredIDs returns all wired provider IDs in default registration order.
func (r *Router[T]) RegisteredIDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.order)
}

// Effective returns enabled, wired providers in control-plane order, bypassing
// open circuits when healthy alternatives exist.
func (r *Router[T]) Effective(ctx context.Context) []Entry[T] {
	orderedIDs := r.resolvedEnabledIDs(ctx)
	now := r.now()

	r.mu.RLock()
	defer r.mu.RUnlock()
	healthy := make([]Entry[T], 0, len(orderedIDs))
	var (
		bestTripped     Entry[T]
		bestTrippedTime time.Time
		hasTripped      bool
	)
	for _, id := range orderedIDs {
		entry, ok := r.entries[id]
		if !ok {
			continue
		}
		if h := r.health[id]; h != nil && now.Before(h.circuitOpenUntil) {
			if !hasTripped || h.circuitOpenUntil.Before(bestTrippedTime) {
				bestTripped = entry
				bestTrippedTime = h.circuitOpenUntil
				hasTripped = true
			}
			continue
		}
		healthy = append(healthy, entry)
	}
	if len(healthy) > 0 {
		return healthy
	}
	if hasTripped {
		return []Entry[T]{bestTripped}
	}
	return nil
}

// EffectiveIDs returns Effective(ctx) provider IDs.
func (r *Router[T]) EffectiveIDs(ctx context.Context) []string {
	entries := r.Effective(ctx)
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return ids
}

// Primary returns the first effective provider.
func (r *Router[T]) Primary(ctx context.Context) (Entry[T], bool) {
	entries := r.Effective(ctx)
	if len(entries) == 0 {
		return Entry[T]{}, false
	}
	return entries[0], true
}

// Call executes fn across Effective(ctx) with failover, circuit breaking, and
// operational event emission.
func (r *Router[T]) Call(ctx context.Context, operation string, fn func(ctx context.Context, entry Entry[T]) error) (string, error) {
	candidates := r.Effective(ctx)
	if len(candidates) == 0 {
		return "", fmt.Errorf("%w: %s", ErrNoAvailableProvider, r.serviceID)
	}
	var firstFailed string
	var firstFailedErr error
	var lastErr error
	for i, entry := range candidates {
		err := fn(ctx, entry)
		if err == nil {
			r.RecordSuccess(ctx, entry.ID)
			if firstFailed != "" {
				r.emit(ctx, Event{
					Type:       EventFailover,
					ServiceID:  r.serviceID,
					ProviderID: firstFailed,
					FailoverTo: entry.ID,
					Operation:  operation,
					Error:      truncateErr(firstFailedErr),
					OccurredAt: r.now(),
				})
			}
			return entry.ID, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return entry.ID, err
		}
		if r.isProviderFault(err) {
			r.RecordFailure(ctx, entry.ID, operation, err)
		}
		if firstFailed == "" {
			firstFailed = entry.ID
			firstFailedErr = err
		}
		if !r.shouldFailover(err) || i == len(candidates)-1 || ctx.Err() != nil {
			return entry.ID, err
		}
	}
	return "", lastErr
}

// RecordSuccess updates success stats and emits EventRecovered after failures.
func (r *Router[T]) RecordSuccess(ctx context.Context, providerID string) {
	key := strings.ToLower(strings.TrimSpace(providerID))
	enabled := slices.Contains(r.resolvedEnabledIDs(ctx), key)
	now := r.now()
	r.mu.Lock()
	h, ok := r.health[key]
	if !ok {
		r.mu.Unlock()
		return
	}
	wasUnhealthy := h.consecutiveFailures > 0 || now.Before(h.circuitOpenUntil)
	h.totalSuccesses++
	h.consecutiveFailures = 0
	h.lastSuccessAt = now
	h.lastError = ""
	h.circuitOpenUntil = time.Time{}
	snap := toHealth(key, h, enabled, now)
	r.mu.Unlock()

	if wasUnhealthy {
		r.emit(ctx, Event{
			Type:       EventRecovered,
			ServiceID:  r.serviceID,
			ProviderID: key,
			Health:     &snap,
			OccurredAt: now,
		})
	}
}

// RecordFailure records a failure, trips the circuit at failureThreshold, and emits events.
func (r *Router[T]) RecordFailure(ctx context.Context, providerID, operation string, err error) {
	key := strings.ToLower(strings.TrimSpace(providerID))
	enabled := slices.Contains(r.resolvedEnabledIDs(ctx), key)
	now := r.now()
	errText := truncateErr(err)

	r.mu.Lock()
	h, ok := r.health[key]
	if !ok {
		r.mu.Unlock()
		return
	}
	wasOpen := now.Before(h.circuitOpenUntil)
	h.totalFailures++
	h.consecutiveFailures++
	h.lastFailureAt = now
	h.lastError = errText
	opened := false
	if h.consecutiveFailures >= r.failureThreshold {
		h.circuitOpenUntil = now.Add(r.circuitCooldown)
		opened = !wasOpen
	}
	snap := toHealth(key, h, enabled, now)
	r.mu.Unlock()

	r.emit(ctx, Event{
		Type:       EventFailure,
		ServiceID:  r.serviceID,
		ProviderID: key,
		Operation:  operation,
		Error:      errText,
		Health:     &snap,
		OccurredAt: now,
	})
	if opened {
		r.emit(ctx, Event{
			Type:       EventCircuitOpened,
			ServiceID:  r.serviceID,
			ProviderID: key,
			Operation:  operation,
			Error:      errText,
			Health:     &snap,
			OccurredAt: now,
		})
	}
}

// ResetHealth clears failure counters and closes an open circuit for providerID.
func (r *Router[T]) ResetHealth(providerID string) bool {
	key := strings.ToLower(strings.TrimSpace(providerID))
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.health[key]
	if !ok {
		return false
	}
	h.consecutiveFailures = 0
	h.lastError = ""
	h.circuitOpenUntil = time.Time{}
	return true
}

// HealthSnapshots returns live health telemetry for every registered provider.
func (r *Router[T]) HealthSnapshots(ctx context.Context) []ProviderHealth {
	enabled := make(map[string]bool)
	for _, id := range r.resolvedEnabledIDs(ctx) {
		enabled[id] = true
	}
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ProviderHealth, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, toHealth(id, r.health[id], enabled[id], now))
	}
	return out
}

func (r *Router[T]) resolvedEnabledIDs(ctx context.Context) []string {
	r.mu.RLock()
	resolver := r.resolver
	fallback := slices.Clone(r.order)
	hasLoaded := r.hasLoadedRules
	lastLoaded := slices.Clone(r.lastLoadedIDs)
	r.mu.RUnlock()

	ids := fallback
	loadedNow := false
	if resolver != nil {
		if rules := resolver.OrderedProviders(ctx, r.serviceID); rules != nil {
			loadedNow = true
			ids = make([]string, 0, len(rules))
			seen := make(map[string]struct{}, len(rules))
			for _, rule := range rules {
				if rule.Enabled {
					id := strings.ToLower(strings.TrimSpace(rule.ID))
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
		} else if hasLoaded {
			// Retain the last known good rule set during transient resolver
			// outages so an operator kill switch is never silently undone.
			ids = lastLoaded
		}
	}

	routeChanged := false
	r.mu.Lock()
	if loadedNow {
		r.hasLoadedRules = true
		r.lastLoadedIDs = slices.Clone(ids)
	}
	if !r.hasLastRoute {
		r.hasLastRoute = true
		r.lastRoute = slices.Clone(ids)
	} else if !slices.Equal(r.lastRoute, ids) {
		r.lastRoute = slices.Clone(ids)
		routeChanged = true
	}
	r.mu.Unlock()

	if routeChanged {
		r.emit(ctx, Event{
			Type:       EventRouteChanged,
			ServiceID:  r.serviceID,
			Reason:     "effective provider route updated",
			OccurredAt: r.now(),
		})
	}
	return ids
}

func (r *Router[T]) emit(ctx context.Context, ev Event) {
	r.mu.RLock()
	emitter := r.emitter
	r.mu.RUnlock()
	if emitter != nil {
		emitter.Emit(ctx, ev)
	}
}

func toHealth(id string, h *healthRecord, enabled bool, now time.Time) ProviderHealth {
	snap := ProviderHealth{ProviderID: id, Status: HealthHealthy}
	if h != nil {
		snap.TotalSuccesses = h.totalSuccesses
		snap.TotalFailures = h.totalFailures
		snap.ConsecutiveFailures = h.consecutiveFailures
		snap.LastError = h.lastError
		snap.LastFailureAt = h.lastFailureAt
		snap.LastSuccessAt = h.lastSuccessAt
		if now.Before(h.circuitOpenUntil) {
			snap.CircuitOpenUntil = h.circuitOpenUntil
		}
	}
	switch {
	case !enabled:
		snap.Status = HealthDisabled
	case !snap.CircuitOpenUntil.IsZero():
		snap.Status = HealthTripped
	case snap.ConsecutiveFailures > 0:
		snap.Status = HealthDegraded
	default:
		snap.Status = HealthHealthy
	}
	return snap
}

func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	s := strings.TrimSpace(err.Error())
	if len(s) <= 240 {
		return s
	}
	cut := 240
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
