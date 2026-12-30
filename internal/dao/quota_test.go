package dao

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func newQuotaTestContext(t *testing.T) Context {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "core.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(30000)"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, models.MigrateCoreDB(db))
	application := app.NewApplication()
	application.SetCoreDB(db)
	return NewContext(application)
}

func TestApplyQuotaDeltas(t *testing.T) {
	ctx := newQuotaTestContext(t)
	var workers sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		workers.Go(func() {
			errs <- RunInCoreTx(ctx, func(tx Context) error {
				mutation := NewAdminMutation(tx).Billing()
				if _, err := mutation.LockBillingUser(0); err != nil {
					return err
				}
				return mutation.ApplyQuotaDeltas([]billing.QuotaUsage{{QuotaID: 1, PeriodStart: 10, Metric: billing.MetricCalls, Used: 1}, {QuotaID: 2, PeriodStart: 20, Metric: billing.MetricTokens, Used: 2}})
			})
		})
	}
	workers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	m := NewAdminMutation(ctx).Billing()
	require.NoError(t, m.ApplyQuotaDeltas([]billing.QuotaUsage{{QuotaID: 1, PeriodStart: 20, Metric: billing.MetricCalls, Used: 5}}))
	rollback := errors.New("rollback")
	require.ErrorIs(t, RunInCoreTx(ctx, func(tx Context) error {
		if err := NewAdminMutation(tx).Billing().ApplyQuotaDeltas([]billing.QuotaUsage{{QuotaID: 1, PeriodStart: 10, Metric: billing.MetricRawCost, Used: 8}}); err != nil {
			return err
		}
		return rollback
	}), rollback)
	rows, err := NewAdminQuery(ctx).Billing().LoadQuotaUsages([]billing.QuotaUsageKey{{QuotaID: 1, PeriodStart: 10}, {QuotaID: 2, PeriodStart: 20}, {QuotaID: 2, PeriodStart: 10}})
	require.NoError(t, err)
	require.Equal(t, []billing.QuotaUsage{{QuotaID: 1, PeriodStart: 10, Metric: billing.MetricCalls, Used: 20}, {QuotaID: 2, PeriodStart: 20, Metric: billing.MetricTokens, Used: 40}}, rows)
}

func TestWalletOnce(t *testing.T) {
	ctx := newQuotaTestContext(t)
	user := models.User{Username: "billing-test"}
	require.NoError(t, ctx.GetCoreDB().Create(&user).Error)
	m := NewAdminMutation(ctx).Billing()
	id, err := m.EnsureWallet(user.ID, -10, 5)
	require.NoError(t, err)
	again, err := m.EnsureWallet(user.ID, 100, 0)
	require.NoError(t, err)
	require.NotZero(t, id)
	require.Equal(t, id, again)
	require.NoError(t, m.AdjustWallet(user.ID, 30))
	q := NewAdminQuery(ctx).Billing()
	balances, err := q.WalletBalances([]uint{user.ID, user.ID + 1})
	require.NoError(t, err)
	require.Equal(t, map[uint]WalletBalance{user.ID: {Remaining: 15, Used: 5}}, balances)
	sources, err := q.ListFundingSources(user.ID, time.Now())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Equal(t, id, sources[0].ID)
	require.Len(t, sources[0].Quotas, 1)
}

func TestQuotaHistoryKeepsUsageAndSubscriptionTemplateCopy(t *testing.T) {
	ctx := newQuotaTestContext(t)
	m, q := NewAdminMutation(ctx).Billing(), NewAdminQuery(ctx).Billing()
	start := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	cutover := start.Add(time.Hour)
	spec := billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 10, Period: billing.Period{Kind: billing.PeriodInterval, Duration: 5 * time.Hour}}
	plan := models.Plan{Name: "starter", DurationDays: 2, Quotas: datatypes.JSONSlice[billing.QuotaSpec]{spec}}
	require.NoError(t, m.CreatePlan(&plan))
	source := models.FundingSource{UserID: 12, PlanID: plan.ID, OperationID: "one", StartsAt: start.Unix(), ExpiresAt: start.Add(48 * time.Hour).Unix()}
	require.NoError(t, m.CreateFundingSource(&source, plan.Quotas))
	duplicate := models.FundingSource{UserID: 12, OperationID: "one"}
	require.Error(t, m.CreateFundingSource(&duplicate, plan.Quotas))
	plan.Quotas[0].Limit = 1000
	require.NoError(t, m.UpdatePlan(&plan))
	require.NoError(t, m.DeletePlan(plan.ID))
	sources, err := q.ListFundingSources(source.UserID, start)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Len(t, sources[0].Quotas, 1)
	old := sources[0].Quotas[0]
	require.EqualValues(t, 10, old.Limit)
	require.Equal(t, start.Unix(), old.Period.StartAt(start.Add(time.Minute)))
	require.NoError(t, m.ApplyQuotaDeltas([]billing.QuotaUsage{{QuotaID: old.ID, PeriodStart: start.Unix(), Metric: old.Metric, Used: 3}}))
	spec = old.QuotaSpec
	spec.Limit = 20
	sameID, err := m.UpdateQuota(old.ID, spec, cutover)
	require.NoError(t, err)
	require.Equal(t, old.ID, sameID)
	spec.Metric = billing.MetricTokens
	newID, err := m.UpdateQuota(old.ID, spec, cutover)
	require.NoError(t, err)
	require.NotEqual(t, old.ID, newID)
	owners := []billing.QuotaOwner{{OwnerType: old.OwnerType, OwnerID: old.OwnerID}}
	before, err := q.ListQuotas(owners, cutover.Add(-time.Second))
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, old.ID, before[0].ID)
	require.EqualValues(t, 20, before[0].Limit)
	after, err := q.ListQuotas(owners, cutover)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, newID, after[0].ID)
	usage, err := q.LoadQuotaUsages([]billing.QuotaUsageKey{{QuotaID: old.ID, PeriodStart: start.Unix()}, {QuotaID: newID, PeriodStart: start.Unix()}})
	require.NoError(t, err)
	require.Equal(t, []billing.QuotaUsage{{QuotaID: old.ID, PeriodStart: start.Unix(), Metric: billing.MetricCalls, Used: 3}}, usage)
}
