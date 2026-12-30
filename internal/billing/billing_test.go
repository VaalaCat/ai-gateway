package billing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testQuota(id uint, owner OwnerType, metric Metric, limit int64, kind PeriodKind) Quota {
	return Quota{ID: id, OwnerType: owner, QuotaSpec: QuotaSpec{Metric: metric, Limit: limit, Period: Period{Kind: kind}}}
}

func TestSettleMixedMetrics(t *testing.T) {
	start := time.Date(2024, 6, 16, 23, 59, 50, 0, time.UTC)
	week := time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)
	interval := testQuota(2, OwnerFundingSource, MetricBilledCost, 300000, PeriodInterval)
	interval.Period = Period{Kind: PeriodInterval, Anchor: start.Add(-time.Hour), Duration: 5 * time.Hour}
	rules := BudgetRules{
		FundingSources: []FundingSource{
			{ID: 5, IsWallet: true, Quotas: []Quota{testQuota(1, OwnerFundingSource, MetricBilledCost, 500000, PeriodLifetime)}},
			{ID: 6, Priority: 1, ExpiresAt: start.Add(10 * time.Second), Quotas: []Quota{
				interval, testQuota(3, OwnerFundingSource, MetricBilledCost, 300000, PeriodWeekly), testQuota(4, OwnerFundingSource, MetricTokens, 1500, PeriodLifetime),
			}},
		},
		Limits: []Quota{
			testQuota(5, OwnerChannel, MetricRawCost, 300000, PeriodLifetime), testQuota(6, OwnerGroup, MetricBilledCost, 200000, PeriodLifetime),
			testQuota(7, OwnerToken, MetricCalls, 2, PeriodLifetime), testQuota(7, OwnerToken, MetricCalls, 2, PeriodLifetime),
		},
	}
	request := Request{Kind: RequestModel, UserID: 1, ChannelID: 8, StartedAt: start, Pricing: Pricing{InputPrice: 1000, OutputPrice: 1000, CacheReadPrice: 1000, PriceRatio: 0.5, ConsumesQuota: true}}
	usage := Usage{Dispatched: true, PromptTokens: 1000, CompletionTokens: 500, CacheReadTokens: 500}
	got, err := Settle(request, usage, rules, []QuotaUsage{{QuotaID: 3, PeriodStart: week.AddDate(0, 0, 7).Unix(), Used: 300000}})
	require.NoError(t, err)
	require.EqualValues(t, 6, got.FundingSourceID)
	require.Equal(t, int64(100000), got.Costs.TotalCost)
	require.Equal(t, int64(200000), got.Costs.RawTotal)
	require.Equal(t, []QuotaUsage{
		{QuotaID: 2, PeriodStart: start.Add(-time.Hour).Unix(), Metric: MetricBilledCost, Used: 100000},
		{QuotaID: 3, PeriodStart: week.Unix(), Metric: MetricBilledCost, Used: 100000},
		{QuotaID: 4, Metric: MetricTokens, Used: 1500},
		{QuotaID: 5, Metric: MetricRawCost, Used: 200000},
		{QuotaID: 6, Metric: MetricBilledCost, Used: 100000},
		{QuotaID: 7, Metric: MetricCalls, Used: 1},
	}, got.Deltas)
}

func TestFundingSelection(t *testing.T) {
	request := Request{Kind: RequestAPI, UserID: 1, Pricing: Pricing{ConsumesQuota: true, PricePerCall: 300000}}
	source := func(id uint, limit int64, wallet bool) FundingSource {
		return FundingSource{ID: id, IsWallet: wallet, Quotas: []Quota{testQuota(id, OwnerFundingSource, MetricBilledCost, limit, PeriodLifetime)}}
	}
	for _, tc := range []struct {
		name    string
		sources []FundingSource
		want    uint
	}{
		{"same priority uses ID", []FundingSource{source(2, 500000, false), source(1, 500000, false)}, 1},
		{"no split", []FundingSource{source(1, 200000, false), source(2, 500000, false)}, 2},
		{"wallet debt", []FundingSource{source(1, 200000, true), source(2, 200000, false)}, 1},
		{"last subscription debt", []FundingSource{source(1, 200000, false), source(2, 100000, false)}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := tc.sources[0].ID
			got, err := Settle(request, Usage{Dispatched: true}, BudgetRules{FundingSources: tc.sources}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.FundingSourceID)
			require.Equal(t, []QuotaUsage{{QuotaID: tc.want, Metric: MetricBilledCost, Used: 300000}}, got.Deltas)
			require.Equal(t, first, tc.sources[0].ID)
		})
	}
}

func TestAPIFundingEligibility(t *testing.T) {
	request := Request{Kind: RequestAPI, UserID: 1, Pricing: Pricing{PricePerCall: 100000, ConsumesQuota: true}}
	sub := FundingSource{ID: 1, Priority: 10, Quotas: []Quota{testQuota(1, OwnerFundingSource, MetricTokens, 1, PeriodLifetime)}}
	wallet := FundingSource{ID: 2, IsWallet: true, Quotas: []Quota{testQuota(2, OwnerFundingSource, MetricBilledCost, 10000000, PeriodLifetime)}}
	balances := []QuotaUsage{{QuotaID: 1, Metric: MetricTokens, Used: 1}}
	rules := BudgetRules{FundingSources: []FundingSource{sub, wallet}}
	require.True(t, Check(request, rules, balances).Allowed)
	settlement, err := Settle(request, Usage{Dispatched: true}, rules, balances)
	require.NoError(t, err)
	require.EqualValues(t, 2, settlement.FundingSourceID)
	require.Len(t, settlement.Deltas, 1)
	require.Equal(t, int64(9900000), wallet.Quotas[0].Limit-settlement.Deltas[0].Used)
	rules.FundingSources = []FundingSource{sub}
	require.Equal(t, Decision{Reason: "insufficient_quota"}, Check(request, rules, balances))
	settlement, err = Settle(request, Usage{Dispatched: true}, rules, balances)
	require.ErrorIs(t, err, ErrNoFundingSource)
	require.EqualValues(t, 100000, settlement.Costs.TotalCost)
	rules.FundingSources[0].Quotas = append(rules.FundingSources[0].Quotas, testQuota(3, OwnerFundingSource, MetricCalls, 20, PeriodLifetime))
	settlement, err = Settle(request, Usage{Dispatched: true}, rules, balances)
	require.NoError(t, err)
	require.Equal(t, []QuotaUsage{{QuotaID: 3, Metric: MetricCalls, Used: 1}}, settlement.Deltas)
}

func TestCheckKnownLimitsAndFreeRequests(t *testing.T) {
	request := Request{Kind: RequestModel, UserID: 1, ChannelID: 3, Pricing: Pricing{Free: true, InputPrice: 1}}
	rules := BudgetRules{Limits: []Quota{
		testQuota(1, OwnerToken, MetricBilledCost, 0, PeriodLifetime), testQuota(2, OwnerChannel, MetricCalls, 1, PeriodLifetime),
	}}
	require.Equal(t, Decision{Allowed: true}, Check(request, rules, nil))
	rules.FundingUnknown = true
	require.Equal(t, Decision{Reason: "channel_limit"}, Check(request, rules, []QuotaUsage{{QuotaID: 2, Used: 1}}))
	request.Pricing = Pricing{InputPrice: 1, ConsumesQuota: true}
	require.Equal(t, Decision{Reason: "admin_limit"}, Check(request, rules, nil))
	rules.Limits = nil
	require.Equal(t, Decision{Allowed: true, Reason: "unknown"}, Check(request, rules, nil))
	require.Equal(t, Settlement{}, func() Settlement {
		got, err := Settle(request, Usage{}, rules, nil)
		require.NoError(t, err)
		return got
	}())
}

func TestSystemRequestChecksBilledChannelLimitWithoutFunding(t *testing.T) {
	request := Request{Kind: RequestModel, ChannelID: 3, Pricing: Pricing{InputPrice: 10, ConsumesQuota: true}}
	rules := BudgetRules{Limits: []Quota{testQuota(1, OwnerChannel, MetricBilledCost, 100, PeriodLifetime)}}
	balances := []QuotaUsage{{QuotaID: 1, Metric: MetricBilledCost, Used: 100}}
	require.Equal(t, Decision{Reason: "channel_limit"}, Check(request, rules, balances))
	require.True(t, Check(request, rules, nil).Allowed)
	got, err := Settle(request, Usage{Dispatched: true, PromptTokens: 100}, rules, balances)
	require.NoError(t, err)
	require.Zero(t, got.FundingSourceID)
	require.Equal(t, []QuotaUsage{{QuotaID: 1, Metric: MetricBilledCost, Used: 100}}, got.Deltas)
	request.Pricing.Free = true
	require.True(t, Check(request, rules, balances).Allowed)
}

func TestLegacyUsageSkipsCallQuotaButKeepsBilledCost(t *testing.T) {
	request := Request{Kind: RequestModel, UserID: 1, Pricing: Pricing{InputPrice: 10}}
	rules := BudgetRules{
		FundingSources: []FundingSource{
			{ID: 1, Priority: 1, Quotas: []Quota{testQuota(1, OwnerFundingSource, MetricCalls, 10, PeriodLifetime)}},
			{ID: 2, IsWallet: true, Quotas: []Quota{testQuota(2, OwnerFundingSource, MetricBilledCost, 100, PeriodLifetime)}},
		},
		Limits: []Quota{testQuota(3, OwnerToken, MetricCalls, 10, PeriodLifetime)},
	}
	got, err := Settle(request, Usage{Dispatched: true, SkipCallCount: true, PromptTokens: 100}, rules, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.FundingSourceID)
	require.Equal(t, []QuotaUsage{{QuotaID: 2, Metric: MetricBilledCost, Used: 100}}, got.Deltas)
}
