package plan

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
)

// withRequest 给 rctx 装一个带 context 的 *http.Request，
// 让 quotaFilter 的 fctx.Rctx.Request.Context() 不 nil-panic。
func withRequest(rctx *state.RelayContext) *state.RelayContext {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/", nil)
	rctx.Request = req
	return rctx
}

func walletTestSource(userID uint, limit int64) billing.FundingSource {
	return billing.FundingSource{UserID: userID, IsWallet: true, Quotas: []billing.Quota{{QuotaSpec: billing.QuotaSpec{Metric: billing.MetricBilledCost, Limit: limit, Period: billing.Period{Kind: billing.PeriodLifetime}}}}}
}

func TestQuotaCandidateMatrix(t *testing.T) {
	at := time.Now()
	ui := &app.UserInfo{UserID: 7, TokenID: 8, GroupID: 9}
	store := &stubAgentCache{modelConfigs: map[string]*models.ModelConfig{"m": {InputPrice: 1}}}
	paid := ScoredCandidate{Channel: &models.Channel{}, Source: state.SourceAdmin, SourceID: 1}
	free := ScoredCandidate{Channel: &models.Channel{Free: true}, Source: state.SourceAdmin, SourceID: 2}
	private := ScoredCandidate{Channel: &models.Channel{}, Source: state.SourcePrivate, SourceID: 1}
	owners := billing.Request{UserID: 7, TokenID: 8, GroupID: 9, ChannelID: 1}.QuotaOwners()
	owners = append(owners, billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: 2})
	emptyWallet := walletTestSource(7, 0)
	subscription := walletTestSource(7, 10)
	subscription.IsWallet = false
	exhausted := func(kind billing.OwnerType, id uint) billing.Quota {
		return billing.Quota{OwnerType: kind, OwnerID: id, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls}}
	}
	for _, tc := range []struct {
		name     string
		sources  []billing.FundingSource
		limits   []billing.Quota
		in, want []ScoredCandidate
		drop     DropCode
	}{
		{name: "套餐有余量", sources: []billing.FundingSource{emptyWallet, subscription}, in: []ScoredCandidate{paid}, want: []ScoredCandidate{paid}},
		{name: "只保留免费", sources: []billing.FundingSource{emptyWallet}, in: []ScoredCandidate{paid, free}, want: []ScoredCandidate{free}},
		{name: "只有渠道超限", sources: []billing.FundingSource{subscription}, limits: []billing.Quota{exhausted(billing.OwnerChannel, 1)}, in: []ScoredCandidate{paid}},
		{name: "渠道超限换候选", sources: []billing.FundingSource{subscription}, limits: []billing.Quota{exhausted(billing.OwnerChannel, 1)}, in: []ScoredCandidate{paid, free}, want: []ScoredCandidate{free}},
		{name: "私有同号不拦", sources: []billing.FundingSource{emptyWallet}, limits: []billing.Quota{exhausted(billing.OwnerChannel, 1)}, in: []ScoredCandidate{paid, private}, want: []ScoredCandidate{private}},
		{name: "已知组额度仍拦免费", limits: []billing.Quota{exhausted(billing.OwnerGroup, 9)}, in: []ScoredCandidate{free}, drop: DropInsufficientQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &FilterContext{Store: store, UserInfo: ui, RealModel: "m", StartedAt: at, Budget: protocol.BudgetData{Owners: owners, Sources: tc.sources, Limits: tc.limits}}
			got, drop := quotaFilter{}.Apply(ctx, tc.in)
			require.Equal(t, tc.drop, drop)
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestChannelQuotaRollover(t *testing.T) {
	before := time.Date(2026, 12, 29, 23, 59, 59, 0, time.UTC)
	channel := &models.Channel{ChannelCore: models.ChannelCore{ID: 1, Status: 1}, Free: true}
	originalStatus := channel.Status
	owner := billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: 1}
	quota := billing.Quota{ID: 5, OwnerType: owner.OwnerType, OwnerID: owner.OwnerID, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 2, Period: billing.Period{Kind: billing.PeriodDaily}}}
	store := &stubAgentCache{channels: []*models.Channel{channel}, budget: protocol.BudgetData{Owners: []billing.QuotaOwner{owner}, Limits: []billing.Quota{quota}, Usages: []billing.QuotaUsage{{QuotaID: 5, Metric: billing.MetricCalls, PeriodStart: before.Truncate(24 * time.Hour).Unix(), Used: 2}}}}
	store.settings.RetryMaxChannels = 2
	for _, tc := range []struct {
		at     time.Time
		cutoff int64
		want   error
	}{
		{before, 0, state.ErrNoChannelAvailable}, {before.Add(time.Second), 0, nil},
		{before.Add(time.Second), before.Add(time.Second).Unix(), state.ErrNoChannelAvailable},
		{before.Add(time.Second), before.Add(time.Hour).Unix(), nil},
	} {
		channel.DisableAt = tc.cutoff
		rctx := newTestRelayContext(store, "m", nil, 0)
		rctx.Input.StartTime = tc.at
		require.ErrorIs(t, NewSolver(nil).Solve(rctx), tc.want)
		require.Equal(t, originalStatus, channel.Status)
	}
}
