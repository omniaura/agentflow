package afchain

import (
	"math"
	"sort"
	"sync"
	"time"
)

// CompactedBucket aggregates flow events by (bucket, chain, market, actor, flow_type).
type CompactedBucket struct {
	BucketStart  time.Time `json:"bucket_start"`
	Chain        ChainID   `json:"chain"`
	MarketID     string    `json:"market_id"`
	ActorRef     string    `json:"actor_ref"`
	FlowType     FlowType  `json:"flow_type"`
	TotalAmount  float64   `json:"total_amount"`
	EventCount   int       `json:"event_count"`
	AvgSpotPrice float64   `json:"avg_spot_price"`
	TotalUSD     float64   `json:"total_usd"`
}

type bucketKey struct {
	bucketUnix int64
	chain      ChainID
	marketID   string
	actorRef   string
	flowType   FlowType
}

// DefaultSeenHorizon is the replay deduplication horizon retained across
// FlowLedger.Compact calls so long-lived ledgers do not grow unboundedly.
const DefaultSeenHorizon = 24 * time.Hour

// FlowLedger provides deduplicated ingestion and deterministic time-bucket
// compaction for chain capital flow events.
type FlowLedger struct {
	mu          sync.Mutex
	seenHorizon time.Duration
	seenIDs     map[string]time.Time
	raw         []FlowEvent
	compacted   map[bucketKey]*CompactedBucket
}

// NewFlowLedger creates an empty FlowLedger with DefaultSeenHorizon replay dedup.
func NewFlowLedger() *FlowLedger {
	return NewFlowLedgerWithHorizon(DefaultSeenHorizon)
}

// NewFlowLedgerWithHorizon creates a FlowLedger that retains accepted EventIDs
// for replayHorizon past the latest compacted event timestamp. A non-positive
// horizon falls back to DefaultSeenHorizon.
func NewFlowLedgerWithHorizon(replayHorizon time.Duration) *FlowLedger {
	if replayHorizon <= 0 {
		replayHorizon = DefaultSeenHorizon
	}
	return &FlowLedger{
		seenHorizon: replayHorizon,
		seenIDs:     make(map[string]time.Time),
		compacted:   make(map[bucketKey]*CompactedBucket),
	}
}

// Append records ev unless its EventID has already been accepted within the
// ledger's replay horizon. Empty EventIDs are rejected.
func (l *FlowLedger) Append(ev FlowEvent) bool {
	if ev.EventID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.seenIDs[ev.EventID]; exists {
		return false
	}
	ts := ev.Timestamp.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	l.seenIDs[ev.EventID] = ts
	l.raw = append(l.raw, ev)
	return true
}

// SeenCount returns the number of EventIDs currently retained in the dedup map.
func (l *FlowLedger) SeenCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seenIDs)
}

// Compact folds buffered raw events into time buckets of size bucketDur
// (defaulting to 1 hour if <= 0) and returns the newly updated buckets.
func (l *FlowLedger) Compact(bucketDur time.Duration) []CompactedBucket {
	if bucketDur <= 0 {
		bucketDur = time.Hour
	}
	bucketSec := int64(bucketDur / time.Second)
	if bucketSec <= 0 {
		bucketSec = 1
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.raw) == 0 {
		return nil
	}

	touched := make(map[bucketKey]struct{}, len(l.raw))
	var newestTS time.Time
	for _, ev := range l.raw {
		evTS := ev.Timestamp.UTC()
		if evTS.After(newestTS) {
			newestTS = evTS
		}
		ts := evTS.Unix()
		startSec := (ts / bucketSec) * bucketSec
		if ts < 0 && ts%bucketSec != 0 {
			startSec -= bucketSec
		}
		key := bucketKey{
			bucketUnix: startSec,
			chain:      NormalizeChainID(string(ev.Chain)),
			marketID:   ev.MarketID,
			actorRef:   ev.ActorRef,
			flowType:   ev.FlowType,
		}
		row, ok := l.compacted[key]
		if !ok {
			row = &CompactedBucket{
				BucketStart:  time.Unix(startSec, 0).UTC(),
				Chain:        key.chain,
				MarketID:     ev.MarketID,
				ActorRef:     ev.ActorRef,
				FlowType:     ev.FlowType,
				TotalAmount:  ev.Amount,
				EventCount:   1,
				AvgSpotPrice: ev.SpotPrice,
				TotalUSD:     ev.USDValue,
			}
			l.compacted[key] = row
		} else {
			prevCount := float64(row.EventCount)
			row.TotalAmount += ev.Amount
			row.EventCount++
			row.AvgSpotPrice = ((row.AvgSpotPrice * prevCount) + ev.SpotPrice) / float64(row.EventCount)
			row.TotalUSD += ev.USDValue
		}
		touched[key] = struct{}{}
	}
	l.raw = l.raw[:0]
	if !newestTS.IsZero() && l.seenHorizon > 0 {
		pruneBefore := newestTS.Add(-l.seenHorizon)
		for id, ts := range l.seenIDs {
			if ts.Before(pruneBefore) {
				delete(l.seenIDs, id)
			}
		}
	}

	out := make([]CompactedBucket, 0, len(touched))
	for key := range touched {
		out = append(out, *l.compacted[key])
	}
	sortBuckets(out)
	return out
}

// Buckets returns a sorted snapshot of all compacted buckets matching optional filters.
func (l *FlowLedger) Buckets(chain ChainID, marketID, actorRef string) []CompactedBucket {
	wantChain := NormalizeChainID(string(chain))
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]CompactedBucket, 0, len(l.compacted))
	for _, row := range l.compacted {
		if wantChain != "" && row.Chain != wantChain {
			continue
		}
		if marketID != "" && row.MarketID != marketID {
			continue
		}
		if actorRef != "" && row.ActorRef != actorRef {
			continue
		}
		out = append(out, *row)
	}
	sortBuckets(out)
	return out
}

func sortBuckets(rows []CompactedBucket) {
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].BucketStart.Equal(rows[j].BucketStart) {
			return rows[i].BucketStart.Before(rows[j].BucketStart)
		}
		if rows[i].Chain != rows[j].Chain {
			return rows[i].Chain < rows[j].Chain
		}
		if rows[i].MarketID != rows[j].MarketID {
			return rows[i].MarketID < rows[j].MarketID
		}
		if rows[i].ActorRef != rows[j].ActorRef {
			return rows[i].ActorRef < rows[j].ActorRef
		}
		return rows[i].FlowType < rows[j].FlowType
	})
}

// ComputeCapitalPulse calculates network-wide inflow, outflow, net flow, and top
// market movers across compacted buckets within [now-window, now].
func ComputeCapitalPulse(buckets []CompactedBucket, chain ChainID, window time.Duration, now time.Time) CapitalPulse {
	if window <= 0 {
		window = 24 * time.Hour
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	wantChain := NormalizeChainID(string(chain))
	cutoff := now.Add(-window)

	byMarket := make(map[string]*MarketFlowSummary)
	pulse := CapitalPulse{
		Chain:       wantChain,
		WindowSec:   int64(window / time.Second),
		GeneratedAt: now.UTC(),
	}

	for _, b := range buckets {
		if wantChain != "" && b.Chain != wantChain {
			continue
		}
		if b.BucketStart.Before(cutoff) || b.BucketStart.After(now) {
			continue
		}
		m, ok := byMarket[b.MarketID]
		if !ok {
			m = &MarketFlowSummary{MarketID: b.MarketID}
			byMarket[b.MarketID] = m
		}
		switch {
		case b.FlowType.IsInflow():
			m.Inflow += b.TotalAmount
			m.NetFlow += b.TotalAmount
			pulse.TotalInflow += b.TotalAmount
			pulse.NetFlow += b.TotalAmount
		case b.FlowType.IsOutflow():
			m.Outflow += b.TotalAmount
			m.NetFlow -= b.TotalAmount
			pulse.TotalOutflow += b.TotalAmount
			pulse.NetFlow -= b.TotalAmount
		}
	}

	var inflows, outflows []MarketFlowSummary
	for _, m := range byMarket {
		if m.NetFlow > 0 {
			inflows = append(inflows, *m)
		} else if m.NetFlow < 0 {
			outflows = append(outflows, *m)
		}
	}
	sort.Slice(inflows, func(i, j int) bool {
		if inflows[i].NetFlow != inflows[j].NetFlow {
			return inflows[i].NetFlow > inflows[j].NetFlow
		}
		return inflows[i].MarketID < inflows[j].MarketID
	})
	sort.Slice(outflows, func(i, j int) bool {
		if outflows[i].NetFlow != outflows[j].NetFlow {
			return outflows[i].NetFlow < outflows[j].NetFlow
		}
		return outflows[i].MarketID < outflows[j].MarketID
	})
	if len(inflows) > 5 {
		inflows = inflows[:5]
	}
	if len(outflows) > 5 {
		outflows = outflows[:5]
	}
	pulse.TopInflowMarkets = inflows
	pulse.TopOutflowMarkets = outflows
	return pulse
}

// ComputeReleaseImpact returns a bounded 0..100 score quantifying how heavily
// a capital flow impacts a market given its pool liquidity depth and emission
// weight (0..1).
func ComputeReleaseImpact(flowAmount, poolLiquidity, emissionWeight float64) float64 {
	if flowAmount <= 0 || poolLiquidity <= 0 {
		return 0
	}
	if emissionWeight < 0 {
		emissionWeight = 0
	}
	if emissionWeight > 1 {
		emissionWeight = 1
	}
	depthRatio := flowAmount / poolLiquidity
	// Log-scaled liquidity pressure amplified by emission/release weight.
	raw := math.Log1p(depthRatio*100.0) / math.Log1p(100.0) * 100.0 * (0.5 + 0.5*emissionWeight)
	if raw < 0 {
		return 0
	}
	if raw > 100 {
		return 100
	}
	return math.Round(raw*100) / 100
}
