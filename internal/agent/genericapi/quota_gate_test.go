package genericapi

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/cache"
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/VaalaCat/ai-gateway/internal/settings"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type quotaBudgetStub struct {
	data  protocol.BudgetData
	calls int
}

func (s *quotaBudgetStub) GetBudget(_ context.Context, _ []billing.QuotaOwner, _ time.Time) protocol.BudgetData {
	s.calls++
	return s.data
}

func TestAPIGateUnknownVsEmpty(t *testing.T) {
	user := billing.QuotaOwner{OwnerType: billing.OwnerUser, OwnerID: 7}
	for _, tc := range []struct {
		name   string
		budget protocol.BudgetData
		paid   bool
		want   error
	}{
		{name: "未知可放行", paid: true},
		{name: "已知无来源", budget: protocol.BudgetData{Owners: []billing.QuotaOwner{user}}, paid: true, want: ErrInsufficientQuota},
		{name: "免费仍检查次数", budget: protocol.BudgetData{Owners: []billing.QuotaOwner{user}, Limits: []billing.Quota{{ID: 1, OwnerType: user.OwnerType, OwnerID: user.OwnerID, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls}}}}, want: ErrInsufficientQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &quotaBudgetStub{data: tc.budget}
			err := NewQuotaGate(stub, &quotaSettings{}).Allow(t.Context(), billing.Request{Kind: billing.RequestAPI, UserID: 7, StartedAt: time.Now(), Pricing: billing.Pricing{ConsumesQuota: tc.paid}})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, 1, stub.calls)
		})
	}
}

type quotaSettings struct{ current settings.AgentSettings }

func (s *quotaSettings) Settings() settings.AgentSettings { return s.current }

type silentBudgetRPC struct {
	app.WSClient
	calls   atomic.Int32
	started chan struct{}
}

func (c *silentBudgetRPC) Call(ctx context.Context, _ string, _ any) (json.RawMessage, error) {
	if c.calls.Add(1) == 1 {
		close(c.started)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAPIGateBudgetNoReplyStopsWaitingOnCancellation(t *testing.T) {
	client := &silentBudgetRPC{started: make(chan struct{})}
	store := cache.NewStore(client, config.AgentCacheConfig{})
	t.Cleanup(store.Close)
	syncer := cache.NewSyncer(store, client, nil, zap.NewNop(), 0)
	t.Cleanup(func() { syncer.EndControlSession(syncer.CurrentControlSession()) })
	gate := NewQuotaGate(store, store)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- gate.Allow(ctx, billing.Request{Kind: billing.RequestAPI, UserID: 7, TokenID: 8, GroupID: 9, StartedAt: time.Now(), Pricing: billing.Pricing{ConsumesQuota: true}})
	}()
	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("缺少冷预算查询")
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("预算不回包时未停止等待")
	}
	require.EqualValues(t, 1, client.calls.Load())
}
