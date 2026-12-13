package chain_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afchain"
)

// exampleProvider shows the minimal adapter a consumer implements to plug any
// blockchain (such as Bittensor, Ethereum, Solana, or Base) into afchain.
type exampleProvider struct{}

func (exampleProvider) ChainInfo() afchain.ChainInfo {
	return afchain.ChainInfo{
		ID:           "bittensor",
		Name:         "Bittensor",
		NativeSymbol: "TAO",
		Decimals:     9,
		Capabilities: afchain.CapAccountBalance | afchain.CapBlockInspect | afchain.CapFlowEvents | afchain.CapMarketPools,
	}
}

func (exampleProvider) ValidateAddress(addr string) error {
	if addr == "" {
		return afchain.ErrInvalidAddress
	}
	return nil
}

func (exampleProvider) GetAccountBalance(_ context.Context, addr string) (afchain.AccountBalance, error) {
	return afchain.AccountBalance{
		Chain:        "bittensor",
		Address:      addr,
		NativeSymbol: "TAO",
		Free:         "12.5",
		Total:        "12.5",
		BlockNumber:  5000000,
	}, nil
}

func (exampleProvider) GetBlock(_ context.Context, _ afchain.BlockRef) (afchain.Block, error) {
	return afchain.Block{Chain: "bittensor", Number: 5000000, Hash: "0xexample", Finalized: true}, nil
}

func (exampleProvider) GetTransaction(_ context.Context, hash string) (afchain.Transaction, error) {
	return afchain.Transaction{Chain: "bittensor", Hash: hash, Status: "success"}, nil
}

func (exampleProvider) GetMarketPools(_ context.Context, marketIDs []string) ([]afchain.MarketPool, error) {
	out := make([]afchain.MarketPool, 0, len(marketIDs))
	for _, id := range marketIDs {
		out = append(out, afchain.MarketPool{
			Chain:        "bittensor",
			MarketID:     id,
			BaseAsset:    "ALPHA",
			QuoteAsset:   "TAO",
			BaseReserve:  10000,
			QuoteReserve: 2500,
			SpotPrice:    0.25,
		})
	}
	return out, nil
}

func TestExampleMultiChainWorkflow(t *testing.T) {
	reg, err := afchain.NewRegistry(exampleProvider{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	provider, err := reg.Get("bittensor")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	bal, err := provider.GetAccountBalance(context.Background(), "demo-actor")
	if err != nil {
		t.Fatalf("GetAccountBalance: %v", err)
	}
	if bal.Total != "12.5" {
		t.Fatalf("unexpected balance: %+v", bal)
	}

	spec := afchain.WatcherSpec{
		ID:             "watcher-demo",
		OwnerID:        "owner-demo",
		Chain:          "bittensor",
		FeedType:       afchain.FeedRotation,
		Audience:       afchain.AudienceOwnerOnly,
		QuietStartHour: 22,
		QuietEndHour:   7,
		Timezone:       "UTC",
	}
	router, err := afchain.NewAlertRouter(spec)
	if err != nil {
		t.Fatalf("NewAlertRouter: %v", err)
	}

	matcher := afchain.NewRotationMatcher(15 * time.Minute)
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	matcher.Observe(afchain.FlowEvent{
		EventID: "u1", Chain: "bittensor", Timestamp: now, MarketID: "10", ActorRef: "demo-actor",
		FlowType: afchain.FlowUnstake, Amount: 100,
	})
	matches := matcher.Observe(afchain.FlowEvent{
		EventID: "s1", Chain: "bittensor", Timestamp: now.Add(2 * time.Minute), MarketID: "118", ActorRef: "demo-actor",
		FlowType: afchain.FlowStake, Amount: 100,
	})
	if len(matches) != 1 {
		t.Fatalf("expected 1 rotation match, got %d", len(matches))
	}

	decision := router.Route(afchain.Alert{
		ID:       "alert-1",
		Chain:    "bittensor",
		FeedType: afchain.FeedRotation,
		Audience: afchain.AudienceOwnerOnly,
		Summary:  fmt.Sprintf("Rotation %s -> %s (%.0f TAO)", matches[0].FromMarket, matches[0].ToMarket, matches[0].Amount),
	}, "owner-demo", now)
	if decision != afchain.DecisionDispatched {
		t.Fatalf("expected dispatched, got %s", decision)
	}
}
