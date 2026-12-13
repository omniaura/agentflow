// Package afchain provides chain-agnostic contracts, provider registries, flow
// ledger compaction, rotation/threshold evaluators, quiet-hours alert routing,
// and canonical tool specifications for multi-chain agent workloads.
//
// This package holds no secrets, signing keys, or chain-specific RPC clients.
// Concrete chains (such as Bittensor, Ethereum, Solana, or Base) implement
// Provider and optionally StreamProvider in the consuming application.
package afchain

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	// ErrUnsupportedChain is returned when a requested chain is not registered.
	ErrUnsupportedChain = errors.New("afchain: unsupported chain")
	// ErrUnsupportedCapability is returned when a provider does not support an operation.
	ErrUnsupportedCapability = errors.New("afchain: unsupported chain capability")
	// ErrInvalidAddress is returned when an on-chain address fails validation.
	ErrInvalidAddress = errors.New("afchain: invalid chain address")
	// ErrInvalidWatcher is returned when a watcher specification fails validation.
	ErrInvalidWatcher = errors.New("afchain: invalid watcher specification")
)

// ChainID identifies a blockchain network in normalized lowercase form
// (for example "bittensor", "ethereum", "solana", "base").
type ChainID string

// NormalizeChainID returns a trimmed lowercase ChainID.
func NormalizeChainID(raw string) ChainID {
	return ChainID(strings.ToLower(strings.TrimSpace(raw)))
}

// Capability advertises which read/stream features a chain provider implements.
type Capability uint32

const (
	CapAccountBalance Capability = 1 << iota
	CapBlockInspect
	CapTxInspect
	CapFlowEvents
	CapMarketPools
	CapWatchStream
)

// Has reports whether all bits in want are present on c.
func (c Capability) Has(want Capability) bool {
	return want != 0 && c&want == want
}

// ChainInfo describes static metadata and capabilities of a registered chain.
type ChainInfo struct {
	ID           ChainID    `json:"id"`
	Name         string     `json:"name"`
	NativeSymbol string     `json:"native_symbol"`
	Decimals     int        `json:"decimals"`
	Capabilities Capability `json:"capabilities"`
}

// AccountBalance represents an on-chain account's balance snapshot.
type AccountBalance struct {
	Chain        ChainID        `json:"chain"`
	Address      string         `json:"address"`
	Label        string         `json:"label,omitempty"`
	NativeSymbol string         `json:"native_symbol"`
	Free         string         `json:"free"`
	Reserved     string         `json:"reserved,omitempty"`
	Staked       string         `json:"staked,omitempty"`
	Total        string         `json:"total"`
	USDValue     *float64       `json:"usd_value,omitempty"`
	BlockNumber  uint64         `json:"block_number"`
	BlockHash    string         `json:"block_hash,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// BlockRef selects a block by latest/finalized, explicit number, or hash.
type BlockRef struct {
	Number    *uint64 `json:"number,omitempty"`
	Hash      string  `json:"hash,omitempty"`
	Finalized bool    `json:"finalized,omitempty"`
}

// Block represents a chain-agnostic block header and summary.
type Block struct {
	Chain        ChainID       `json:"chain"`
	Number       uint64        `json:"number"`
	Hash         string        `json:"hash"`
	ParentHash   string        `json:"parent_hash,omitempty"`
	Timestamp    time.Time     `json:"timestamp"`
	TxCount      int           `json:"tx_count"`
	Finalized    bool          `json:"finalized"`
	Transactions []Transaction `json:"transactions,omitempty"`
}

// Transaction represents a chain-agnostic transaction or Substrate extrinsic.
type Transaction struct {
	Chain       ChainID        `json:"chain"`
	Hash        string         `json:"hash"`
	BlockNumber uint64         `json:"block_number"`
	BlockHash   string         `json:"block_hash,omitempty"`
	Index       int            `json:"index"`
	Timestamp   time.Time      `json:"timestamp"`
	Sender      string         `json:"sender,omitempty"`
	Recipient   string         `json:"recipient,omitempty"`
	Method      string         `json:"method,omitempty"`
	Amount      string         `json:"amount,omitempty"`
	Fee         string         `json:"fee,omitempty"`
	Status      string         `json:"status"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// FlowType classifies a capital movement event.
type FlowType string

const (
	FlowStake       FlowType = "stake"
	FlowUnstake     FlowType = "unstake"
	FlowTransferIn  FlowType = "transfer_in"
	FlowTransferOut FlowType = "transfer_out"
	FlowSwapIn      FlowType = "swap_in"
	FlowSwapOut     FlowType = "swap_out"
)

// IsInflow reports whether ft represents capital entering a market or account.
func (ft FlowType) IsInflow() bool {
	return ft == FlowStake || ft == FlowTransferIn || ft == FlowSwapIn
}

// IsOutflow reports whether ft represents capital leaving a market or account.
func (ft FlowType) IsOutflow() bool {
	return ft == FlowUnstake || ft == FlowTransferOut || ft == FlowSwapOut
}

// FlowEvent is a normalized capital flow event enriched with spot pricing.
type FlowEvent struct {
	EventID     string         `json:"event_id"`
	Chain       ChainID        `json:"chain"`
	BlockNumber uint64         `json:"block_number"`
	BlockHash   string         `json:"block_hash,omitempty"`
	Timestamp   time.Time      `json:"timestamp"`
	MarketID    string         `json:"market_id"`
	ActorRef    string         `json:"actor_ref"`
	FlowType    FlowType       `json:"flow_type"`
	Amount      float64        `json:"amount"`
	AssetSymbol string         `json:"asset_symbol"`
	SpotPrice   float64        `json:"spot_price"`
	USDValue    float64        `json:"usd_value,omitempty"`
	IsOwnerKey  bool           `json:"is_owner_key,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// MarketPool represents an AMM or subnet liquidity pool snapshot.
type MarketPool struct {
	Chain              ChainID        `json:"chain"`
	MarketID           string         `json:"market_id"`
	Name               string         `json:"name,omitempty"`
	BaseAsset          string         `json:"base_asset"`
	QuoteAsset         string         `json:"quote_asset"`
	BaseReserve        float64        `json:"base_reserve"`
	QuoteReserve       float64        `json:"quote_reserve"`
	SpotPrice          float64        `json:"spot_price"`
	NetFlow24h         float64        `json:"net_flow_24h,omitempty"`
	ReleaseImpactScore float64        `json:"release_impact_score,omitempty"`
	BlockNumber        uint64         `json:"block_number"`
	Timestamp          time.Time      `json:"timestamp"`
	Metadata           map[string]any `json:"metadata,omitempty"`
}

// MarketFlowSummary aggregates net flow for one market inside a CapitalPulse.
type MarketFlowSummary struct {
	MarketID string  `json:"market_id"`
	Inflow   float64 `json:"inflow"`
	Outflow  float64 `json:"outflow"`
	NetFlow  float64 `json:"net_flow"`
}

// CapitalPulse summarizes network-wide capital flows across markets.
type CapitalPulse struct {
	Chain             ChainID             `json:"chain"`
	WindowSec         int64               `json:"window_sec"`
	TotalInflow       float64             `json:"total_inflow"`
	TotalOutflow      float64             `json:"total_outflow"`
	NetFlow           float64             `json:"net_flow"`
	TopInflowMarkets  []MarketFlowSummary `json:"top_inflow_markets,omitempty"`
	TopOutflowMarkets []MarketFlowSummary `json:"top_outflow_markets,omitempty"`
	GeneratedAt       time.Time           `json:"generated_at"`
}

// BlockEvents bundles one finalized block with its extracted flow events.
type BlockEvents struct {
	Block  Block       `json:"block"`
	Events []FlowEvent `json:"events"`
}

// Provider is the chain-agnostic read interface implemented by each blockchain
// adapter (for example Bittensor, Ethereum, Solana, or Base).
type Provider interface {
	ChainInfo() ChainInfo
	ValidateAddress(addr string) error
	GetAccountBalance(ctx context.Context, addr string) (AccountBalance, error)
	GetBlock(ctx context.Context, ref BlockRef) (Block, error)
	GetTransaction(ctx context.Context, hash string) (Transaction, error)
	GetMarketPools(ctx context.Context, marketIDs []string) ([]MarketPool, error)
}

// StreamProvider is an optional interface for chain providers that support
// live finalized-block subscriptions and archive range backfill on reconnect.
type StreamProvider interface {
	Provider
	SubscribeBlocks(ctx context.Context, fromBlock uint64, handler func(context.Context, BlockEvents) error) error
	FetchBlockRange(ctx context.Context, fromBlock, toBlock uint64) ([]BlockEvents, error)
}

// Registry stores chain providers keyed by normalized ChainID.
type Registry struct {
	mu        sync.RWMutex
	providers map[ChainID]Provider
}

// NewRegistry creates an empty multi-chain provider registry.
func NewRegistry(providers ...Provider) (*Registry, error) {
	r := &Registry{providers: make(map[ChainID]Provider, len(providers))}
	for _, p := range providers {
		if err := r.Register(p); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Register adds or replaces a provider in the registry.
func (r *Registry) Register(p Provider) error {
	if p == nil {
		return errors.New("afchain: nil provider")
	}
	info := p.ChainInfo()
	id := NormalizeChainID(string(info.ID))
	if id == "" {
		return errors.New("afchain: provider ChainInfo.ID is empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providers == nil {
		r.providers = make(map[ChainID]Provider)
	}
	r.providers[id] = p
	return nil
}

// Get returns the provider registered for chain, or ErrUnsupportedChain.
func (r *Registry) Get(chain string) (Provider, error) {
	id := NormalizeChainID(chain)
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedChain, id)
	}
	return p, nil
}

// Chains returns metadata for all registered chains sorted by normalized ChainID.
func (r *Registry) Chains() []ChainInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ChainInfo, 0, len(r.providers))
	for id, p := range r.providers {
		info := p.ChainInfo()
		info.ID = id
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}
