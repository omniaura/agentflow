package afchain_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afchain"
)

type stubProvider struct {
	info afchain.ChainInfo
}

func (s stubProvider) ChainInfo() afchain.ChainInfo { return s.info }
func (s stubProvider) ValidateAddress(addr string) error {
	if addr == "" {
		return afchain.ErrInvalidAddress
	}
	return nil
}
func (s stubProvider) GetAccountBalance(_ context.Context, addr string) (afchain.AccountBalance, error) {
	return afchain.AccountBalance{
		Chain:        s.info.ID,
		Address:      addr,
		NativeSymbol: s.info.NativeSymbol,
		Free:         "10.5",
		Total:        "10.5",
		BlockNumber:  1000,
	}, nil
}
func (s stubProvider) GetBlock(_ context.Context, ref afchain.BlockRef) (afchain.Block, error) {
	num := uint64(1000)
	if ref.Number != nil {
		num = *ref.Number
	}
	return afchain.Block{Chain: s.info.ID, Number: num, Hash: "0xblock", Finalized: true}, nil
}
func (s stubProvider) GetTransaction(_ context.Context, hash string) (afchain.Transaction, error) {
	return afchain.Transaction{Chain: s.info.ID, Hash: hash, Status: "success"}, nil
}
func (s stubProvider) GetMarketPools(_ context.Context, marketIDs []string) ([]afchain.MarketPool, error) {
	out := make([]afchain.MarketPool, 0, len(marketIDs))
	for _, id := range marketIDs {
		out = append(out, afchain.MarketPool{Chain: s.info.ID, MarketID: id, SpotPrice: 0.25})
	}
	return out, nil
}

func TestRegistryMultiChain(t *testing.T) {
	bt := stubProvider{info: afchain.ChainInfo{ID: "Bittensor", Name: "Bittensor", NativeSymbol: "TAO", Decimals: 9, Capabilities: afchain.CapAccountBalance | afchain.CapMarketPools}}
	eth := stubProvider{info: afchain.ChainInfo{ID: "ethereum", Name: "Ethereum", NativeSymbol: "ETH", Decimals: 18, Capabilities: afchain.CapAccountBalance}}

	reg, err := afchain.NewRegistry(bt, eth)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	got, err := reg.Get(" BITTENSOR ")
	if err != nil {
		t.Fatalf("Get bittensor: %v", err)
	}
	if got.ChainInfo().NativeSymbol != "TAO" {
		t.Fatalf("unexpected symbol: %s", got.ChainInfo().NativeSymbol)
	}
	if !got.ChainInfo().Capabilities.Has(afchain.CapMarketPools) {
		t.Fatalf("expected CapMarketPools capability")
	}

	if _, err := reg.Get("solana"); !errors.Is(err, afchain.ErrUnsupportedChain) {
		t.Fatalf("expected ErrUnsupportedChain, got %v", err)
	}

	chains := reg.Chains()
	if len(chains) != 2 || chains[0].Name != "Bittensor" || chains[1].Name != "Ethereum" {
		t.Fatalf("unexpected chains list: %+v", chains)
	}
}

func TestFlowLedgerCompactionPulseAndReleaseImpact(t *testing.T) {
	ledger := afchain.NewFlowLedger()
	base := time.Date(2026, 12, 13, 10, 5, 0, 0, time.UTC)

	ev1 := afchain.FlowEvent{
		EventID: "ev-1", Chain: "bittensor", BlockNumber: 100, Timestamp: base,
		MarketID: "118", ActorRef: "actor_a", FlowType: afchain.FlowStake, Amount: 40, SpotPrice: 0.20, USDValue: 8000,
	}
	ev2 := afchain.FlowEvent{
		EventID: "ev-2", Chain: "bittensor", BlockNumber: 101, Timestamp: base.Add(10 * time.Minute),
		MarketID: "118", ActorRef: "actor_a", FlowType: afchain.FlowStake, Amount: 60, SpotPrice: 0.30, USDValue: 12000,
	}
	ev3 := afchain.FlowEvent{
		EventID: "ev-3", Chain: "bittensor", BlockNumber: 102, Timestamp: base.Add(15 * time.Minute),
		MarketID: "118", ActorRef: "actor_b", FlowType: afchain.FlowUnstake, Amount: 25, SpotPrice: 0.25, USDValue: 5000,
	}

	if !ledger.Append(ev1) || ledger.Append(ev1) {
		t.Fatalf("expected duplicate EventID to be suppressed")
	}
	if ledger.Append(afchain.FlowEvent{}) {
		t.Fatalf("expected empty EventID to be rejected")
	}
	ledger.Append(ev2)
	ledger.Append(ev3)

	compacted := ledger.Compact(time.Hour)
	if len(compacted) != 2 {
		t.Fatalf("expected 2 compacted buckets, got %d", len(compacted))
	}

	buckets := ledger.Buckets("bittensor", "118", "")
	if len(buckets) != 2 {
		t.Fatalf("expected 2 buckets for market 118, got %d", len(buckets))
	}
	if math.Abs(buckets[0].TotalAmount-100) > 1e-9 || math.Abs(buckets[0].AvgSpotPrice-0.25) > 1e-9 {
		t.Fatalf("unexpected stake bucket: %+v", buckets[0])
	}

	pulse := afchain.ComputeCapitalPulse(buckets, "bittensor", 24*time.Hour, base.Add(time.Hour))
	if math.Abs(pulse.NetFlow-75) > 1e-9 || len(pulse.TopInflowMarkets) != 1 || pulse.TopInflowMarkets[0].MarketID != "118" {
		t.Fatalf("unexpected capital pulse: %+v", pulse)
	}

	score := afchain.ComputeReleaseImpact(500, 1000, 0.8)
	if score <= 0 || score > 100 {
		t.Fatalf("release impact score out of bounds: %v", score)
	}
	if afchain.ComputeReleaseImpact(0, 1000, 0.5) != 0 {
		t.Fatalf("expected zero release impact for zero flow")
	}
}

func TestRotationMatcherPartialRemainders(t *testing.T) {
	matcher := afchain.NewRotationMatcher(15 * time.Minute)
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	if got := matcher.Observe(afchain.FlowEvent{
		EventID: "u1", Chain: "bittensor", Timestamp: t0, MarketID: "10", ActorRef: "actor_a",
		FlowType: afchain.FlowUnstake, Amount: 50,
	}); len(got) != 0 {
		t.Fatalf("expected no match on unstake, got %+v", got)
	}

	m1 := matcher.Observe(afchain.FlowEvent{
		EventID: "s1", Chain: "bittensor", Timestamp: t0.Add(5 * time.Minute), MarketID: "118", ActorRef: "actor_a",
		FlowType: afchain.FlowStake, Amount: 45,
	})
	if len(m1) != 1 || m1[0].FromMarket != "10" || m1[0].ToMarket != "118" || math.Abs(m1[0].Amount-45) > 1e-9 {
		t.Fatalf("unexpected first rotation match: %+v", m1)
	}

	m2 := matcher.Observe(afchain.FlowEvent{
		EventID: "s2", Chain: "bittensor", Timestamp: t0.Add(8 * time.Minute), MarketID: "64", ActorRef: "actor_a",
		FlowType: afchain.FlowStake, Amount: 5,
	})
	if len(m2) != 1 || m2[0].FromMarket != "10" || m2[0].ToMarket != "64" || math.Abs(m2[0].Amount-5) > 1e-9 {
		t.Fatalf("expected remainder rotation match of 5, got %+v", m2)
	}
}

func TestRollingThresholdAndCooldown(t *testing.T) {
	tracker := afchain.NewRollingThresholdTracker(time.Hour, 100, 1.0, 5*time.Minute)
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// Dust ignored
	if _, triggered := tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0, ActorRef: "actor_a", Amount: 0.5}); triggered {
		t.Fatalf("dust should not trigger")
	}
	if _, triggered := tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0.Add(time.Minute), ActorRef: "actor_a", Amount: 60}); triggered {
		t.Fatalf("60 should not trigger 100 threshold")
	}
	total, triggered := tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0.Add(2 * time.Minute), ActorRef: "actor_a", Amount: 50})
	if !triggered || math.Abs(total-110) > 1e-9 {
		t.Fatalf("expected trigger at 110, got total=%v triggered=%v", total, triggered)
	}
	// Suppressed during cooldown
	if _, triggered := tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0.Add(3 * time.Minute), ActorRef: "actor_a", Amount: 20}); triggered {
		t.Fatalf("expected cooldown suppression")
	}
	// Fires again after cooldown
	if _, triggered := tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0.Add(8 * time.Minute), ActorRef: "actor_a", Amount: 10}); !triggered {
		t.Fatalf("expected trigger after cooldown expired")
	}
}

func TestWatcherValidationQuietHoursPrivacyAndDelivery(t *testing.T) {
	badSpec := afchain.WatcherSpec{
		OwnerID:        "owner_1",
		Chain:          "bittensor",
		FeedType:       afchain.FeedWhaleFlow,
		QuietStartHour: 25,
		QuietEndHour:   7,
	}
	if err := badSpec.NormalizeAndValidate(); !errors.Is(err, afchain.ErrInvalidWatcher) {
		t.Fatalf("expected ErrInvalidWatcher for quiet_start_hour=25, got %v", err)
	}

	secretSpec := afchain.WatcherSpec{
		OwnerID:  "owner_1",
		Chain:    "bittensor",
		FeedType: afchain.FeedWhaleFlow,
		AuthMode: "webhook_secret",
	}
	if err := secretSpec.NormalizeAndValidate(); !errors.Is(err, afchain.ErrInvalidWatcher) {
		t.Fatalf("expected ErrInvalidWatcher for webhook_secret auth mode, got %v", err)
	}

	ownerSpec := afchain.WatcherSpec{
		ID:             "w-1",
		OwnerID:        "owner_1",
		Chain:          "bittensor",
		FeedType:       afchain.FeedOwnerActivity,
		Audience:       afchain.AudienceOwnerOnly,
		QuietStartHour: 22,
		QuietEndHour:   7,
		Timezone:       "UTC",
	}
	router, err := afchain.NewAlertRouter(ownerSpec)
	if err != nil {
		t.Fatalf("NewAlertRouter: %v", err)
	}

	daytime := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	nighttime := time.Date(2026, 12, 13, 23, 30, 0, 0, time.UTC)

	// Watcher owner_only floor blocks team alert sent to shared channel
	teamAlert := afchain.Alert{ID: "a-team", FeedType: afchain.FeedWhaleFlow, Audience: afchain.AudienceTeam}
	if d := router.Route(teamAlert, "shared_chan", daytime); d != afchain.DecisionBlockedPrivacy {
		t.Fatalf("expected blocked_privacy, got %s", d)
	}
	if len(router.PrivacyBlocks()) != 1 {
		t.Fatalf("expected 1 privacy block recorded")
	}

	// Non-urgent owner alert buffered during quiet hours
	privAlert := afchain.Alert{ID: "a-priv", FeedType: afchain.FeedOwnerActivity, Audience: afchain.AudienceOwnerOnly}
	if d := router.Route(privAlert, "owner_1", nighttime); d != afchain.DecisionBuffered {
		t.Fatalf("expected buffered, got %s", d)
	}

	// Urgent owner override bypasses quiet hours
	urgentAlert := afchain.Alert{ID: "a-urgent", FeedType: afchain.FeedOwnerActivity, Audience: afchain.AudienceOwnerOnly, UrgentOwnerOverride: true}
	if d := router.Route(urgentAlert, "owner_1", nighttime); d != afchain.DecisionDispatched {
		t.Fatalf("expected dispatched for urgent override, got %s", d)
	}

	roundups := router.FlushMorningRoundup()
	if len(roundups) != 1 || roundups[0].Recipient != "owner_1" || roundups[0].Count != 1 {
		t.Fatalf("unexpected morning roundup: %+v", roundups)
	}

	// Team watcher preserves shared recipient in morning roundup
	teamSpec := ownerSpec
	teamSpec.Audience = afchain.AudienceTeam
	teamRouter, err := afchain.NewAlertRouter(teamSpec)
	if err != nil {
		t.Fatalf("NewAlertRouter team: %v", err)
	}
	if d := teamRouter.Route(teamAlert, "team_room", nighttime); d != afchain.DecisionBuffered {
		t.Fatalf("expected team alert buffered, got %s", d)
	}
	teamRoundups := teamRouter.FlushMorningRoundup()
	if len(teamRoundups) != 1 || teamRoundups[0].Recipient != "team_room" {
		t.Fatalf("expected roundup addressed to team_room, got %+v", teamRoundups)
	}

	// DeliveryTracker: 1 alert per streak, immediate on 401, bounded dead-letter queue
	tracker := afchain.NewDeliveryTracker("owner_1", "w-1", 3, 1000)
	if fa, alerted := tracker.Record("d1", 401, "unauthorized", daytime); !alerted || fa == nil || !fa.UrgentOwnerOverride {
		t.Fatalf("expected immediate urgent alert on 401")
	}
	if _, alerted := tracker.Record("d2", 401, "unauthorized", daytime); alerted {
		t.Fatalf("expected no duplicate alert during same degraded streak")
	}
	if _, alerted := tracker.Record("d3", 200, "", daytime); alerted || tracker.Degraded() {
		t.Fatalf("expected recovery on 200")
	}
	for i := range 1050 {
		tracker.Record(fmt.Sprintf("f-%d", i), 503, "unavailable", daytime)
	}
	if len(tracker.DeadLetters()) != 1000 || tracker.DeadLetters()[0].AlertID != "f-50" {
		t.Fatalf("expected dead letters bounded to newest 1000, got len=%d first=%+v", len(tracker.DeadLetters()), tracker.DeadLetters()[0])
	}
}

func TestToolSpecsInventory(t *testing.T) {
	data := afchain.DataToolSpecs()
	if len(data) != 5 {
		t.Fatalf("expected 5 data tools, got %d", len(data))
	}
	props, _ := data[0].Parameters["properties"].(map[string]any)
	if _, ok := props["managed_wallet_id"]; !ok {
		t.Fatalf("expected managed_wallet_id in balance tool schema")
	}
	if len(afchain.WatcherToolSpecs()) != 6 {
		t.Fatalf("expected 6 watcher tools, got %d", len(afchain.WatcherToolSpecs()))
	}
}

func TestCapitalPulseExcludesFutureAndLedgerPrunesSeenHorizon(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	buckets := []afchain.CompactedBucket{
		{BucketStart: now.Add(-time.Hour), Chain: "bittensor", MarketID: "118", FlowType: afchain.FlowStake, TotalAmount: 50},
		{BucketStart: now.Add(2 * time.Hour), Chain: "bittensor", MarketID: "118", FlowType: afchain.FlowStake, TotalAmount: 999},
	}
	pulse := afchain.ComputeCapitalPulse(buckets, "bittensor", 24*time.Hour, now)
	if math.Abs(pulse.NetFlow-50) > 1e-9 {
		t.Fatalf("future bucket leaked into capital pulse: %+v", pulse)
	}

	ledger := afchain.NewFlowLedgerWithHorizon(time.Hour)
	ledger.Append(afchain.FlowEvent{EventID: "old", Chain: "bittensor", Timestamp: now.Add(-3 * time.Hour), MarketID: "118", ActorRef: "a", FlowType: afchain.FlowStake, Amount: 10})
	ledger.Compact(time.Hour)
	if ledger.SeenCount() != 1 {
		t.Fatalf("expected 1 seen id, got %d", ledger.SeenCount())
	}
	ledger.Append(afchain.FlowEvent{EventID: "new", Chain: "bittensor", Timestamp: now, MarketID: "118", ActorRef: "a", FlowType: afchain.FlowStake, Amount: 10})
	ledger.Compact(time.Hour)
	if ledger.SeenCount() != 1 {
		t.Fatalf("expected old seen id pruned past horizon, got %d", ledger.SeenCount())
	}
	// Future-dated event must not erase recent replay deduplication IDs.
	ledger.Append(afchain.FlowEvent{EventID: "future", Chain: "bittensor", Timestamp: now.Add(48 * time.Hour), MarketID: "118", ActorRef: "a", FlowType: afchain.FlowStake, Amount: 10})
	ledger.Compact(time.Hour)
	if ledger.Append(afchain.FlowEvent{EventID: "new", Chain: "bittensor", Timestamp: now, MarketID: "118", ActorRef: "a", FlowType: afchain.FlowStake, Amount: 10}) {
		t.Fatalf("future-dated event prematurely erased recent seen ID")
	}
}

func TestIdleActorEvictionAndBoundedPrivacyBlocks(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	matcher := afchain.NewRotationMatcher(10 * time.Minute)
	matcher.Observe(afchain.FlowEvent{EventID: "u-idle", Chain: "bittensor", Timestamp: t0, MarketID: "1", ActorRef: "idle_actor", FlowType: afchain.FlowUnstake, Amount: 10})
	if matcher.PendingActorCount() != 1 {
		t.Fatalf("expected 1 pending actor")
	}
	matcher.Observe(afchain.FlowEvent{EventID: "u-later", Chain: "bittensor", Timestamp: t0.Add(20 * time.Minute), MarketID: "1", ActorRef: "active_actor", FlowType: afchain.FlowUnstake, Amount: 10})
	if matcher.PendingActorCount() != 1 {
		t.Fatalf("expected expired idle actor swept, got %d", matcher.PendingActorCount())
	}

	tracker := afchain.NewRollingThresholdTracker(10*time.Minute, 100, 1, 5*time.Minute)
	tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0, ActorRef: "idle_actor", Amount: 50})
	tracker.Observe(afchain.FlowEvent{Chain: "bittensor", Timestamp: t0.Add(20 * time.Minute), ActorRef: "active_actor", Amount: 50})
	if tracker.TrackedActorCount() != 1 {
		t.Fatalf("expected idle tracker actor evicted, got %d", tracker.TrackedActorCount())
	}

	router, err := afchain.NewAlertRouter(afchain.WatcherSpec{
		ID: "w-bound", OwnerID: "owner_1", Chain: "bittensor", FeedType: afchain.FeedOwnerActivity, Audience: afchain.AudienceOwnerOnly,
	})
	if err != nil {
		t.Fatalf("NewAlertRouter: %v", err)
	}
	for i := range 1050 {
		router.Route(afchain.Alert{ID: fmt.Sprintf("b-%d", i), FeedType: afchain.FeedOwnerActivity, Audience: afchain.AudienceOwnerOnly}, "other_user", t0)
	}
	blocks := router.PrivacyBlocks()
	if len(blocks) != 1000 || blocks[0].Alert.ID != "b-50" {
		t.Fatalf("expected privacy blocks bounded to newest 1000, got len=%d first=%s", len(blocks), blocks[0].Alert.ID)
	}
}

func TestEdgeCasesNaNColonKeysUrgentOwnerOnlyAnd5xxStreak(t *testing.T) {
	// Normalized chain IDs returned by Chains()
	reg, _ := afchain.NewRegistry(
		stubProvider{info: afchain.ChainInfo{ID: "Zcash"}},
		stubProvider{info: afchain.ChainInfo{ID: "abc"}},
	)
	chains := reg.Chains()
	if chains[0].ID != "abc" || chains[1].ID != "zcash" {
		t.Fatalf("expected normalized sorted chain IDs, got %+v", chains)
	}

	// NaN / bad status rejected by NormalizeAndValidate
	badNaN := afchain.WatcherSpec{OwnerID: "o", Chain: "bittensor", FeedType: afchain.FeedWhaleFlow, RollingThreshold: math.NaN()}
	if err := badNaN.NormalizeAndValidate(); !errors.Is(err, afchain.ErrInvalidWatcher) {
		t.Fatalf("expected ErrInvalidWatcher for NaN threshold, got %v", err)
	}
	badStatus := afchain.WatcherSpec{OwnerID: "o", Chain: "bittensor", FeedType: afchain.FeedWhaleFlow, Status: "pausd"}
	if err := badStatus.NormalizeAndValidate(); !errors.Is(err, afchain.ErrInvalidWatcher) {
		t.Fatalf("expected ErrInvalidWatcher for bad status, got %v", err)
	}

	// Structured actor keys prevent chain/actor colon collision + NaN ignored
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	tracker := afchain.NewRollingThresholdTracker(10*time.Minute, 100, 1, time.Minute)
	if _, trig := tracker.Observe(afchain.FlowEvent{Chain: "eip155:1", ActorRef: "alice", Timestamp: t0, Amount: math.NaN()}); trig {
		t.Fatalf("NaN amount must not trigger")
	}
	tracker.Observe(afchain.FlowEvent{Chain: "eip155:1", ActorRef: "alice", Timestamp: t0, Amount: 60})
	if _, trig := tracker.Observe(afchain.FlowEvent{Chain: "eip155", ActorRef: "1:alice", Timestamp: t0.Add(time.Minute), Amount: 60}); trig {
		t.Fatalf("colon-separated chain/actor pairs must not collide")
	}
	// Late event excludes future observations from its rolling total
	tracker2 := afchain.NewRollingThresholdTracker(10*time.Minute, 100, 1, time.Minute)
	tracker2.Observe(afchain.FlowEvent{Chain: "bittensor", ActorRef: "a", Timestamp: t0.Add(20 * time.Minute), Amount: 60})
	if total, trig := tracker2.Observe(afchain.FlowEvent{Chain: "bittensor", ActorRef: "a", Timestamp: t0, Amount: 50}); trig || math.Abs(total-50) > 1e-9 {
		t.Fatalf("late event should not count future point: total=%v trig=%v", total, trig)
	}

	// Sub-second bucket precision preserved
	ledger := afchain.NewFlowLedger()
	ledger.Append(afchain.FlowEvent{EventID: "ms1", Chain: "bittensor", Timestamp: t0.Add(100 * time.Millisecond), MarketID: "1", ActorRef: "a", FlowType: afchain.FlowStake, Amount: 1})
	ledger.Append(afchain.FlowEvent{EventID: "ms2", Chain: "bittensor", Timestamp: t0.Add(600 * time.Millisecond), MarketID: "1", ActorRef: "a", FlowType: afchain.FlowStake, Amount: 2})
	if got := ledger.Compact(500 * time.Millisecond); len(got) != 2 {
		t.Fatalf("expected 2 sub-second buckets, got %d", len(got))
	}

	// UrgentOwnerOverride only bypasses quiet hours for owner, not team_room; Data deep-cloned
	night := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	teamRouter, _ := afchain.NewAlertRouter(afchain.WatcherSpec{
		ID: "w-t", OwnerID: "owner_1", Chain: "bittensor", FeedType: afchain.FeedWhaleFlow, Audience: afchain.AudienceTeam,
		QuietStartHour: 22, QuietEndHour: 7, Timezone: "UTC",
	})
	payload := map[string]any{"state": "initial"}
	if d := teamRouter.Route(afchain.Alert{ID: "u-team", FeedType: afchain.FeedWhaleFlow, Audience: afchain.AudienceTeam, UrgentOwnerOverride: true, Data: payload}, "team_room", night); d != afchain.DecisionBuffered {
		t.Fatalf("urgent owner override must not bypass quiet hours for non-owner recipient, got %s", d)
	}
	payload["state"] = "mutated"
	roundups := teamRouter.FlushMorningRoundup()
	if roundups[0].Alerts[0].Data["state"] != "initial" {
		t.Fatalf("expected alert Data isolated from caller mutation")
	}

	// DeliveryTracker resets 5xx streak on intervening 404
	dt := afchain.NewDeliveryTracker("owner_1", "w-1", 3, 100)
	dt.Record("e1", 500, "err", t0)
	dt.Record("e2", 404, "not_found", t0)
	if _, alerted := dt.Record("e3", 500, "err", t0); alerted || dt.Degraded() {
		t.Fatalf("intervening 404 should reset consecutive 5xx streak")
	}
}
