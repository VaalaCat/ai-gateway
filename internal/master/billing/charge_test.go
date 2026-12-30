package billing

import (
	"sync"
	"testing"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
)

func TestCommitChargeReplay(t *testing.T) {
	for _, kind := range []corebilling.RequestKind{corebilling.RequestModel, corebilling.RequestAPI} {
		t.Run(string(kind), func(t *testing.T) {
			db, application := setupTestDB(t)
			user := models.User{Username: "charge", Quota: 100, UsedQuota: 20}
			require.NoError(t, db.Create(&user).Error)
			ctx := dao.NewContext(application)
			_, err := dao.NewAdminMutation(ctx).Billing().EnsureWallet(user.ID, 120, 20)
			require.NoError(t, err)
			quota := corebilling.Quota{OwnerType: corebilling.OwnerUser, OwnerID: user.ID, QuotaSpec: corebilling.QuotaSpec{Metric: corebilling.MetricCalls, Limit: 10, Period: corebilling.Period{Kind: corebilling.PeriodLifetime}}}
			require.NoError(t, dao.NewAdminMutation(ctx).Billing().CreateQuota(&quota))
			input := ChargeInput{RequestID: "same-id", Request: corebilling.Request{Kind: kind, UserID: user.ID, StartedAt: time.Now(), Pricing: corebilling.Pricing{PricePerCall: 10, InputPrice: 1}}, Usage: corebilling.Usage{Dispatched: true, PromptTokens: 100}}
			var wg sync.WaitGroup
			results := make(chan bool, 2)
			for range 2 {
				wg.Go(func() {
					copy := input
					if kind == corebilling.RequestModel {
						copy.Log = &models.UsageLog{RequestID: input.RequestID, UserID: user.ID}
					}
					result, err := CommitCharge(ctx, copy)
					if !assertChargeNoError(t, err) {
						return
					}
					results <- result.Inserted
				})
			}
			wg.Wait()
			close(results)
			count := 0
			for inserted := range results {
				if inserted {
					count++
				}
			}
			require.Equal(t, 1, count)
			balances, err := dao.NewAdminQuery(ctx).Billing().WalletBalances([]uint{user.ID})
			require.NoError(t, err)
			require.Equal(t, dao.WalletBalance{Remaining: 90, Used: 30}, balances[user.ID])
			usages, err := dao.NewAdminQuery(ctx).Billing().LoadQuotaUsages([]corebilling.QuotaUsageKey{{QuotaID: quota.ID}})
			require.NoError(t, err)
			require.Equal(t, []corebilling.QuotaUsage{{QuotaID: quota.ID, Metric: corebilling.MetricCalls, Used: 1}}, usages)
		})
	}
}

func assertChargeNoError(t *testing.T, err error) bool {
	t.Helper()
	if err == nil {
		return true
	}
	t.Error(err)
	return false
}

func TestChargeRollback(t *testing.T) {
	db, application := setupTestDB(t)
	user := models.User{Username: "rollback-usage", Quota: 100}
	require.NoError(t, db.Create(&user).Error)
	ctx := dao.NewContext(application)
	m := dao.NewAdminMutation(ctx).Billing()
	_, err := m.EnsureWallet(user.ID, 100, 0)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE TRIGGER reject_charge BEFORE INSERT ON quota_usages BEGIN SELECT RAISE(ABORT, 'usage write failed'); END`).Error)
	input := ChargeInput{RequestID: "rollback", Request: corebilling.Request{Kind: corebilling.RequestAPI, UserID: user.ID, StartedAt: time.Now(), Pricing: corebilling.Pricing{PricePerCall: 10}}, Usage: corebilling.Usage{Dispatched: true}}
	result, err := CommitCharge(ctx, input)
	require.ErrorContains(t, err, "usage write failed")
	require.False(t, result.Inserted)
	require.Empty(t, result.Usages)
	require.Zero(t, countRows(t, db, &models.APIBillingLog{}))
	require.Equal(t, dao.WalletBalance{Remaining: 100}, walletForTest(t, db, user.ID))
	require.NoError(t, db.Exec(`DROP TRIGGER reject_charge`).Error)
	result, err = CommitCharge(ctx, input)
	require.NoError(t, err)
	require.True(t, result.Inserted)
	require.Equal(t, dao.WalletBalance{Remaining: 90, Used: 10}, walletForTest(t, db, user.ID))
}

func TestChargeAcrossMidnight(t *testing.T) {
	db, application := setupTestDB(t)
	user := models.User{Username: "before-midnight", Quota: 100}
	require.NoError(t, db.Create(&user).Error)
	ctx := dao.NewContext(application)
	m := dao.NewAdminMutation(ctx).Billing()
	next := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	start := next.Add(-10 * time.Second)
	spec := corebilling.QuotaSpec{Metric: corebilling.MetricCalls, Limit: 10, Period: corebilling.Period{Kind: corebilling.PeriodDaily, Anchor: next}}
	source := models.FundingSource{UserID: user.ID, StartsAt: next.Add(-24 * time.Hour).Unix(), ExpiresAt: next.Unix()}
	require.NoError(t, m.CreateFundingSource(&source, []corebilling.QuotaSpec{spec}))
	groupQuota := corebilling.Quota{OwnerType: corebilling.OwnerGroup, OwnerID: 7, QuotaSpec: spec}
	require.NoError(t, m.CreateQuota(&groupQuota))
	require.NoError(t, db.Create(&models.ModelConfig{ModelName: "midnight", InputPrice: 1}).Error)
	s := NewCoreFactSettler(application, nil, nil, nil)
	err := s.SettleBatch(t.Context(), "source", []protocol.UsageLogEntry{{
		RequestID: "midnight", UserID: user.ID, GroupID: 7, ModelName: "midnight", PromptTokens: 100,
		ProviderDispatchKnown: true, ProviderDispatched: true, StartedAt: start.Unix(), Timestamp: next.Add(time.Minute).Unix(),
	}})
	require.NoError(t, err)
	var fact models.BillingLog
	require.NoError(t, db.First(&fact).Error)
	require.Equal(t, next.Add(time.Minute).Unix(), fact.CreatedAt)
	require.Equal(t, start.Unix(), fact.StartedAt)
	require.Equal(t, source.ID, fact.FundingSourceID)
	uses, err := dao.NewAdminQuery(ctx).Billing().LoadQuotaUsages([]corebilling.QuotaUsageKey{
		{QuotaID: groupQuota.ID, PeriodStart: spec.Period.StartAt(start)},
		{QuotaID: groupQuota.ID, PeriodStart: spec.Period.StartAt(next)},
	})
	require.NoError(t, err)
	require.Equal(t, []corebilling.QuotaUsage{{QuotaID: groupQuota.ID, PeriodStart: spec.Period.StartAt(start), Metric: corebilling.MetricCalls, Used: 1}}, uses)
}
