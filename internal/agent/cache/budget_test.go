package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type budgetTestClient struct {
	captureWSClient
	calls atomic.Int64
	side  protocol.BudgetData
	fetch func(context.Context, []billing.QuotaOwner) (protocol.BudgetData, error)
}

func (c *budgetTestClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case consts.RPCSyncFetchEntity:
		data, _ := json.Marshal(models.Token{ID: 1, UserID: 2, Key: "test-token"})
		side, _ := json.Marshal(protocol.TokenFetchSide{SchemaVersion: 1, Budget: &c.side})
		return json.Marshal(protocol.FetchEntityResponse{Found: true, Data: data, Side: side})
	case consts.RPCSyncFetchBudget:
		c.calls.Add(1)
		owners := params.(protocol.FetchBudgetRequest).Owners
		if c.fetch != nil {
			data, err := c.fetch(ctx, owners)
			if err != nil {
				return nil, err
			}
			return json.Marshal(data)
		}
		return json.Marshal(protocol.BudgetData{Owners: owners})
	default:
		panic(method)
	}
}

func budgetTestOwners(n int) []billing.QuotaOwner {
	owners := make([]billing.QuotaOwner, n)
	for i := range owners {
		owners[i] = billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: uint(i + 1)}
	}
	return owners
}

func TestBudgetRPCCounts(t *testing.T) {
	owner := billing.QuotaOwner{OwnerType: billing.OwnerToken, OwnerID: 1}
	quota := billing.Quota{ID: 1, OwnerType: owner.OwnerType, OwnerID: owner.OwnerID, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 5, Period: billing.Period{Kind: billing.PeriodLifetime}}}
	for _, tc := range []struct {
		name  string
		data  protocol.BudgetData
		known bool
		rules int
	}{
		{"included", protocol.BudgetData{Owners: []billing.QuotaOwner{owner}, Limits: []billing.Quota{quota}}, true, 1},
		{"unavailable", protocol.BudgetData{Unavailable: []billing.QuotaOwner{owner}}, false, 0},
		{"empty", protocol.BudgetData{Owners: []billing.QuotaOwner{owner}}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &budgetTestClient{side: tc.data}
			store := NewStore(client, config.AgentCacheConfig{})
			defer store.Close()
			NewSyncer(store, client, nil, zap.NewNop(), 0)
			require.NotNil(t, store.GetToken(t.Context(), "test-token"))
			got := store.GetBudget(t.Context(), []billing.QuotaOwner{owner}, time.Now())
			require.Equal(t, tc.known, len(got.Owners) == 1)
			require.Len(t, got.Limits, tc.rules)
			require.Zero(t, client.calls.Load())
			channels := budgetTestOwners(20)
			got = store.GetBudget(t.Context(), append(channels, channels[0]), time.Now())
			require.Len(t, got.Owners, 20)
			require.EqualValues(t, 1, client.calls.Load())
		})
	}
}

func TestBudgetServeStale(t *testing.T) {
	base := time.Date(2026, 12, 28, 23, 59, 0, 0, time.UTC)
	owner := budgetTestOwners(1)[0]
	quota := billing.Quota{ID: 1, OwnerType: owner.OwnerType, OwnerID: owner.OwnerID, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 5, Period: billing.Period{Kind: billing.PeriodDaily, Anchor: base.Truncate(24 * time.Hour)}}}
	called := make(chan struct{}, 1)
	release := make(chan struct{})
	client := &budgetTestClient{fetch: func(ctx context.Context, _ []billing.QuotaOwner) (protocol.BudgetData, error) {
		called <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return protocol.BudgetData{}, errors.New("temporary budget failure")
	}}
	store := NewStore(client, config.AgentCacheConfig{})
	defer store.Close()
	syncer := NewSyncer(store, client, nil, zap.NewNop(), 0)
	var current atomic.Int64
	current.Store(base.Unix())
	store.budget.now = func() time.Time { return time.Unix(current.Load(), 0).UTC() }
	owners := []billing.QuotaOwner{owner}
	row := billing.QuotaUsage{QuotaID: quota.ID, Metric: quota.Metric, PeriodStart: quota.Period.StartAt(base), Used: 5}
	store.ApplyBudget(protocol.BudgetData{Owners: owners, Limits: []billing.Quota{quota}, Usages: []billing.QuotaUsage{row}})
	current.Store(base.Add(59 * time.Second).Unix())
	store.ApplyQuotaUsages([]billing.QuotaUsage{row})
	require.Equal(t, []billing.QuotaUsage{row}, store.GetBudget(t.Context(), owners, store.budget.now()).Usages)
	require.Zero(t, client.calls.Load())
	current.Store(base.Add(61 * time.Second).Unix())
	for range 10 {
		data := store.GetBudget(t.Context(), owners, store.budget.now())
		require.Equal(t, owners, data.Owners)
		require.Empty(t, data.Usages, "昨天的已用量不应出现在新周期")
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("没有开始后台更新")
	}
	require.EqualValues(t, 1, client.calls.Load())
	close(release)
	require.Eventually(t, func() bool {
		_, refreshes := store.cacheLifecycle.ResourceCounts()
		return refreshes == 0
	}, time.Second, time.Millisecond)
	require.True(t, syncer.EndControlSession(syncer.CurrentControlSession()))
	require.Equal(t, []billing.QuotaUsage{row}, store.GetBudget(t.Context(), owners, base).Usages)
	require.Len(t, store.GetBudget(t.Context(), owners, store.budget.now()).Limits, 1)
}

func TestBudgetOutOfOrder(t *testing.T) {
	owner := budgetTestOwners(1)[0]
	owners := []billing.QuotaOwner{owner}
	quota := billing.Quota{ID: 1, OwnerType: owner.OwnerType, OwnerID: owner.OwnerID, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 30, Period: billing.Period{Kind: billing.PeriodLifetime}}}
	row := billing.QuotaUsage{QuotaID: quota.ID, Metric: quota.Metric, Used: 3}
	data := protocol.BudgetData{Owners: owners, Limits: []billing.Quota{quota}, Usages: []billing.QuotaUsage{row}}
	client := &budgetTestClient{captureWSClient: *newCaptureWSClient(), fetch: func(context.Context, []billing.QuotaOwner) (protocol.BudgetData, error) { return data, nil }}
	store := NewStore(client, config.AgentCacheConfig{})
	defer store.Close()
	syncer := NewSyncer(store, client, nil, zap.NewNop(), 0)
	bridge := NewWSBridge(client, store, nil, zap.NewNop())
	var current atomic.Int64
	current.Store(time.Now().Unix())
	store.budget.now = func() time.Time { return time.Unix(current.Load(), 0) }
	bridge.Syncer = syncer
	bridge.Start()
	store.ApplyBudget(data)
	read := func() int64 { return store.GetBudget(t.Context(), owners, time.Now()).Usages[0].Used }
	push := func(used, period int64) {
		view := row
		view.Used, view.PeriodStart = used, period
		raw, err := json.Marshal([]billing.QuotaUsage{view})
		require.NoError(t, err)
		_, err = client.inlineHandlers[consts.RPCSyncQuotaUsages](t.Context(), raw)
		require.NoError(t, err)
	}
	push(20, 0)
	push(10, 0)
	push(99, -1)
	require.EqualValues(t, 20, read())
	// 未收到管理员修改通知时，下一次主动查询也应纠正本地累计值。
	current.Add(61)
	require.Eventually(t, func() bool { return read() == 3 }, time.Second, time.Millisecond)
	push(20, 0)
	old := store.budgetSideReceiver()
	store.InvalidateBudget(owners)
	require.Eventually(t, func() bool { return read() == 3 }, time.Second, time.Millisecond)
	late := row
	late.Used = 40
	old(protocol.BudgetData{Owners: owners, Limits: []billing.Quota{quota}, Usages: []billing.QuotaUsage{late}})
	require.EqualValues(t, 3, read())
	syncer.BeginControlSession(&budgetTestClient{})
	push(42, 0)
	require.EqualValues(t, 3, read())
}

func TestBudgetColdReadsShareBatches(t *testing.T) {
	owners := budgetTestOwners(protocol.FetchBudgetMaxOwners + 20)
	batchLengths := make(chan int, 4)
	release := make(chan struct{})
	client := &budgetTestClient{fetch: func(ctx context.Context, owners []billing.QuotaOwner) (protocol.BudgetData, error) {
		batchLengths <- len(owners)
		select {
		case <-release:
			return protocol.BudgetData{Owners: owners}, nil
		case <-ctx.Done():
			return protocol.BudgetData{}, ctx.Err()
		}
	}}
	store := NewStore(client, config.AgentCacheConfig{})
	defer store.Close()
	NewSyncer(store, client, nil, zap.NewNop(), 0)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first, second := make(chan protocol.BudgetData, 1), make(chan protocol.BudgetData, 1)
	go func() { first <- store.GetBudget(ctx, owners, time.Now()) }()
	select {
	case size := <-batchLengths:
		require.Equal(t, protocol.FetchBudgetMaxOwners, size)
	case <-ctx.Done():
		t.Fatal("没有启动首次批量查询")
	}
	go func() { second <- store.GetBudget(ctx, owners[protocol.FetchBudgetMaxOwners:], time.Now()) }()
	close(release)
	require.Len(t, (<-first).Owners, 20+protocol.FetchBudgetMaxOwners, "首次查询应该返回所有渠道")
	require.Len(t, (<-second).Owners, 20, "同批查询应该拿到尾页渠道")
	require.Equal(t, 20, <-batchLengths)
	require.EqualValues(t, 2, client.calls.Load())
}

func BenchmarkGetBudgetHot(b *testing.B) {
	for _, size := range []int{1, 20} {
		b.Run(fmt.Sprintf("channels-%d", size), func(b *testing.B) {
			client := &budgetTestClient{}
			store := NewStore(client, config.AgentCacheConfig{})
			defer store.Close()
			NewSyncer(store, client, nil, zap.NewNop(), 0)
			owners := budgetTestOwners(size)
			data := protocol.BudgetData{Owners: owners}
			for i, owner := range owners {
				id := uint(i + 1)
				data.Limits = append(data.Limits, billing.Quota{ID: id, OwnerType: owner.OwnerType, OwnerID: owner.OwnerID, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 100, Period: billing.Period{Kind: billing.PeriodLifetime}}})
				data.Usages = append(data.Usages, billing.QuotaUsage{QuotaID: id, Metric: billing.MetricCalls, Used: 3})
			}
			store.ApplyBudget(data)
			ctx, at := b.Context(), time.Now()
			for b.Loop() {
				_ = store.GetBudget(ctx, owners, at)
			}
			b.ReportMetric(float64(client.calls.Load())/float64(b.N), "rpc/op")
		})
	}
}
