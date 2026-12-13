package afchain

// Canonical multi-chain tool names shared across AgentFlow consumers.
const (
	// Read-only multi-chain data tools.
	ToolAccountBalance     = "chain_account_balance"
	ToolInspectBlock       = "chain_inspect_block"
	ToolInspectTransaction = "chain_inspect_transaction"
	ToolQueryFlows         = "chain_query_flows"
	ToolMarketPools        = "chain_market_pools"

	// Conversational durable watcher lifecycle tools.
	ToolCreateWatcher = "create_chain_watcher"
	ToolUpdateWatcher = "update_chain_watcher"
	ToolPauseWatcher  = "pause_chain_watcher"
	ToolResumeWatcher = "resume_chain_watcher"
	ToolDeleteWatcher = "delete_chain_watcher"
	ToolListWatchers  = "list_chain_watchers"
)

// ToolSpec describes one chain-agnostic agent tool contract.
type ToolSpec struct {
	Name        string
	Title       string
	Description string
	Returns     string
	ReadOnly    bool
	Parameters  map[string]any
}

// DataToolSpecs returns the canonical read-only multi-chain data tool contracts.
func DataToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name:  ToolAccountBalance,
			Title: "Inspect chain account balance",
			Description: "Inspect an on-chain account's balance on a supported blockchain (such as 'bittensor'). " +
				"Accepts an explicit address or a user wallet alias/label (resolved server-side without exposing private keys).",
			Returns:  "{ chain, address, label?, native_symbol, free, reserved?, staked?, total, usd_value?, block_number, block_hash? }",
			ReadOnly: true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"chain"},
				"properties": map[string]any{
					"chain":             map[string]any{"type": "string", "description": "Blockchain identifier (e.g. 'bittensor')."},
					"address":           map[string]any{"type": "string", "description": "On-chain address to inspect. Optional when wallet_alias or managed_wallet_id is provided."},
					"wallet_alias":      map[string]any{"type": "string", "description": "Optional alias or label of one of the user's own managed wallets (e.g. 'default' or wallet label)."},
					"managed_wallet_id": map[string]any{"type": "string", "description": "Optional UUID of one of the user's own managed wallets."},
				},
			},
		},
		{
			Name:        ToolInspectBlock,
			Title:       "Inspect chain block",
			Description: "Read a finalized or specific block header and extrinsic/transaction summary on a supported blockchain.",
			Returns:     "{ chain, number, hash, parent_hash?, timestamp, tx_count, finalized, transactions? }",
			ReadOnly:    true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"chain"},
				"properties": map[string]any{
					"chain":        map[string]any{"type": "string", "description": "Blockchain identifier (e.g. 'bittensor')."},
					"block_number": map[string]any{"type": "integer", "description": "Optional block number. Omit for latest finalized block."},
					"block_hash":   map[string]any{"type": "string", "description": "Optional block hash."},
				},
			},
		},
		{
			Name:        ToolInspectTransaction,
			Title:       "Inspect chain transaction",
			Description: "Inspect an on-chain transaction or Substrate extrinsic by hash (or block reference) on a supported blockchain.",
			Returns:     "{ chain, hash, block_number, index, timestamp, sender?, recipient?, method?, amount?, fee?, status, metadata? }",
			ReadOnly:    true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"chain", "hash"},
				"properties": map[string]any{
					"chain": map[string]any{"type": "string", "description": "Blockchain identifier (e.g. 'bittensor')."},
					"hash":  map[string]any{"type": "string", "description": "Transaction or extrinsic hash."},
				},
			},
		},
		{
			Name:  ToolQueryFlows,
			Title: "Query chain flow ledger",
			Description: "Query the compacted multi-market capital flow ledger, matched cross-market rotations, and rolling-window wallet totals " +
				"for a supported blockchain (e.g. Bittensor all-subnet TAO flows).",
			Returns:  "{ chain, window_hours, buckets: [...], rotations?: [...], rolling_totals?: [...], capital_pulse: {...} }",
			ReadOnly: true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"chain"},
				"properties": map[string]any{
					"chain":        map[string]any{"type": "string", "description": "Blockchain identifier (e.g. 'bittensor')."},
					"market_id":    map[string]any{"type": "string", "description": "Optional market/subnet filter (e.g. '118')."},
					"actor_ref":    map[string]any{"type": "string", "description": "Optional address or wallet alias filter."},
					"window_hours": map[string]any{"type": "integer", "description": "Lookback window in hours (default 24, max 720)."},
					"limit":        map[string]any{"type": "integer", "description": "Maximum compacted rows to return (default 50, max 500)."},
				},
			},
		},
		{
			Name:  ToolMarketPools,
			Title: "Query chain market pools and capital pulse",
			Description: "Read AMM/liquidity pool spot prices, reserves, 24h net capital flows, network capital pulse, and release-impact scores " +
				"(e.g. Bittensor SubnetTAO / SubnetAlphaIn pools).",
			Returns:  "{ chain, pools: [...], capital_pulse: {...} }",
			ReadOnly: true,
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"chain"},
				"properties": map[string]any{
					"chain":      map[string]any{"type": "string", "description": "Blockchain identifier (e.g. 'bittensor')."},
					"market_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of market/subnet IDs to inspect."},
				},
			},
		},
	}
}

// WatcherToolSpecs returns the canonical conversational chain-watcher lifecycle
// tool contracts (zero secret copy-paste, no Settings UI required).
func WatcherToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name:  ToolCreateWatcher,
			Title: "Create durable chain watcher",
			Description: "Create a durable, platform-managed blockchain event watcher directly from chat (no webhook secret copy-paste or Settings UI). " +
				"Supports whale_flow, rotation, capital_pulse, release_impact, and owner_activity feeds with quiet hours, morning roundups, " +
				"urgent owner-key overrides, per-audience privacy routing, and built-in delivery-failure alerting.",
			Returns: "{ status, watcher }",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"chain", "feed_type"},
				"properties": map[string]any{
					"chain":               map[string]any{"type": "string", "description": "Blockchain identifier (e.g. 'bittensor')."},
					"feed_type":           map[string]any{"type": "string", "enum": []string{"whale_flow", "rotation", "capital_pulse", "release_impact", "owner_activity"}, "description": "Alert feed type."},
					"audience":            map[string]any{"type": "string", "enum": []string{"owner_only", "team", "channel"}, "description": "Privacy audience policy (default 'owner_only')."},
					"market_filter":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of market/subnet IDs to watch."},
					"actor_filter":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional addresses or wallet aliases to watch."},
					"quiet_start_hour":    map[string]any{"type": "integer", "description": "Local quiet-hours start hour (0-23, default 22)."},
					"quiet_end_hour":      map[string]any{"type": "integer", "description": "Local quiet-hours end hour (0-23, default 7)."},
					"timezone":            map[string]any{"type": "string", "description": "IANA timezone name (default 'UTC')."},
					"rotation_window_sec": map[string]any{"type": "integer", "description": "Unstake-to-stake rotation match window in seconds (default 900)."},
					"rolling_window_sec":  map[string]any{"type": "integer", "description": "Cumulative rolling-window duration in seconds (default 3600)."},
					"rolling_threshold":   map[string]any{"type": "number", "description": "Cumulative native-token threshold per actor (default 100)."},
					"dust_floor":          map[string]any{"type": "number", "description": "Minimum native-token amount to avoid dust noise (default 1)."},
					"cooldown_sec":        map[string]any{"type": "integer", "description": "Per-actor alert cooldown in seconds (default 300)."},
					"digest_cron":         map[string]any{"type": "string", "description": "Optional scheduled digest cron expression."},
				},
			},
		},
		{
			Name:        ToolUpdateWatcher,
			Title:       "Update durable chain watcher",
			Description: "Update thresholds, filters, quiet hours, audience policy, or digest schedule on an existing chain watcher owned by the user.",
			Returns:     "{ status, watcher }",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"watcher_id"},
				"properties": map[string]any{
					"watcher_id":          map[string]any{"type": "string", "description": "Watcher UUID."},
					"audience":            map[string]any{"type": "string", "enum": []string{"owner_only", "team", "channel"}},
					"market_filter":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"actor_filter":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"quiet_start_hour":    map[string]any{"type": "integer"},
					"quiet_end_hour":      map[string]any{"type": "integer"},
					"timezone":            map[string]any{"type": "string"},
					"rotation_window_sec": map[string]any{"type": "integer"},
					"rolling_window_sec":  map[string]any{"type": "integer"},
					"rolling_threshold":   map[string]any{"type": "number"},
					"dust_floor":          map[string]any{"type": "number"},
					"cooldown_sec":        map[string]any{"type": "integer"},
					"digest_cron":         map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        ToolPauseWatcher,
			Title:       "Pause chain watcher",
			Description: "Pause an active chain watcher without losing its cursor, ledger history, or configuration.",
			Returns:     "{ status, watcher }",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"watcher_id"},
				"properties": map[string]any{
					"watcher_id": map[string]any{"type": "string", "description": "Watcher UUID."},
				},
			},
		},
		{
			Name:        ToolResumeWatcher,
			Title:       "Resume chain watcher",
			Description: "Resume a paused or recovered chain watcher.",
			Returns:     "{ status, watcher }",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"watcher_id"},
				"properties": map[string]any{
					"watcher_id": map[string]any{"type": "string", "description": "Watcher UUID."},
				},
			},
		},
		{
			Name:        ToolDeleteWatcher,
			Title:       "Delete chain watcher",
			Description: "Permanently delete a chain watcher owned by the user.",
			Returns:     "{ status, watcher_id }",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"watcher_id"},
				"properties": map[string]any{
					"watcher_id": map[string]any{"type": "string", "description": "Watcher UUID."},
				},
			},
		},
		{
			Name:        ToolListWatchers,
			Title:       "List chain watchers",
			Description: "List the user's durable chain watchers along with status, last processed block, and delivery health.",
			Returns:     "{ watchers: [...], count }",
			ReadOnly:    true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"chain": map[string]any{"type": "string", "description": "Optional blockchain filter (e.g. 'bittensor')."},
				},
			},
		},
	}
}
