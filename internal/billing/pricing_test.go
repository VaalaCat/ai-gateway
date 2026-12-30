package billing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPricingParity(t *testing.T) {
	usage := Usage{Dispatched: true, PromptTokens: 3, CompletionTokens: 3, CacheReadTokens: 1, CacheWriteTokens: 1}
	for _, tc := range []struct {
		name    string
		pricing Pricing
		want    Costs
	}{
		{"free", Pricing{Free: true, InputPrice: 10, PriceRatio: 3}, Costs{RawInputCost: 3, RawTotal: 3, PriceRatio: 1}},
		{"BYOK free", Pricing{BYOK: true, BYOKMode: "free", InputPrice: 10}, Costs{RawInputCost: 3, RawTotal: 3, PriceRatio: 1}},
		{"BYOK service fee", Pricing{BYOK: true, BYOKMode: "service_fee", BYOKServiceFeeRatio: 0.5, InputPrice: 10, OutputPrice: 10}, Costs{RawInputCost: 3, RawOutputCost: 3, RawTotal: 6, InputCost: 1, OutputCost: 1, TotalCost: 2, PriceRatio: 1, BillingFactor: 0.5}},
		{"public default ratio", Pricing{PriceRatio: -1, InputPrice: 10, CacheReadPrice: 20, CacheWritePrice: 30}, Costs{RawInputCost: 3, RawCacheReadCost: 2, RawCacheWriteCost: 3, RawTotal: 8, InputCost: 3, CacheReadCost: 2, CacheWriteCost: 3, TotalCost: 8, PriceRatio: 1, BillingFactor: 1}},
		{"public truncates components before the sum", Pricing{PriceRatio: 0.5, InputPrice: 10, OutputPrice: 10}, Costs{RawInputCost: 3, RawOutputCost: 3, RawTotal: 6, InputCost: 1, OutputCost: 1, TotalCost: 2, PriceRatio: 0.5, BillingFactor: 0.5}},
		{"unpriced", Pricing{}, Costs{PriceRatio: 1, BillingFactor: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Settle(Request{Kind: RequestModel, Pricing: tc.pricing}, usage, BudgetRules{}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Costs)
		})
	}
}
