package billing

import (
	"testing"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/stretchr/testify/require"
)

func TestOpenSubscriptionOnce(t *testing.T) {
	db, application := setupTestDB(t)
	require.NoError(t, db.AutoMigrate(&models.Plan{}))
	user := models.User{Username: "buyer"}
	require.NoError(t, db.Create(&user).Error)
	ctx := dao.NewContext(application)
	m := dao.NewAdminMutation(ctx).Billing()
	_, err := m.EnsureWallet(user.ID, 10_000_000, 0)
	require.NoError(t, err)
	plan := models.Plan{Name: "monthly", Price: 2_000_000, DurationDays: 30, Purchasable: true, Quotas: []corebilling.QuotaSpec{
		{Metric: corebilling.MetricCalls, Limit: 10, Period: corebilling.Period{Kind: corebilling.PeriodLifetime}},
		{Metric: corebilling.MetricTokens, Limit: 1000, Period: corebilling.Period{Kind: corebilling.PeriodLifetime}},
	}}
	require.NoError(t, m.CreatePlan(&plan))
	input := OpenSubscriptionInput{UserID: user.ID, PlanID: plan.ID, OperationID: "first", ExpectedPrice: plan.Price, StartsAt: time.Now()}
	first, err := OpenSubscription(ctx, input)
	require.NoError(t, err)
	second, err := OpenSubscription(ctx, input)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Len(t, first.Quotas, 2)
	require.NotEqual(t, first.Quotas[0].ID, first.Quotas[1].ID)
	require.EqualValues(t, 8_000_000, walletForTest(t, db, user.ID).Remaining)
	input.OperationID = "second"
	another, err := OpenSubscription(ctx, input)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, another.ID)
	input.OperationID = "first"
	input.Grant = true
	_, err = OpenSubscription(ctx, input)
	require.Error(t, err)
	input.OperationID = "grant"
	plan.Purchasable = false
	plan.Quotas[0].Limit = 50
	require.NoError(t, m.UpdatePlan(&plan))
	granted, err := OpenSubscription(ctx, input)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, granted.ID)
	require.EqualValues(t, 50, granted.Quotas[0].Limit)
	input.OperationID, input.Grant = "first", false
	unchanged, err := OpenSubscription(ctx, input)
	require.NoError(t, err)
	require.Equal(t, first.Quotas, unchanged.Quotas)
	require.EqualValues(t, 6_000_000, walletForTest(t, db, user.ID).Remaining)
}

func TestPurchaseVsCharge(t *testing.T) {
	db, application := setupTestDB(t)
	require.NoError(t, db.AutoMigrate(&models.Plan{}))
	ctx := dao.NewContext(application)
	m := dao.NewAdminMutation(ctx).Billing()
	user := models.User{Username: "buyer"}
	require.NoError(t, db.Create(&user).Error)
	_, err := m.EnsureWallet(user.ID, 2_000_000, 0)
	require.NoError(t, err)
	plan := models.Plan{Name: "tokens", Price: 2_000_000, DurationDays: 30, Purchasable: true, Quotas: []corebilling.QuotaSpec{
		{Metric: corebilling.MetricTokens, Limit: 100, Period: corebilling.Period{Kind: corebilling.PeriodLifetime}},
	}}
	require.NoError(t, m.CreatePlan(&plan))
	at := time.Now()
	input := OpenSubscriptionInput{UserID: user.ID, PlanID: plan.ID, OperationID: "first", ExpectedPrice: plan.Price, StartsAt: at}
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_subscription_quota BEFORE INSERT ON quotas BEGIN SELECT RAISE(ABORT, 'forced subscription quota failure'); END`).Error)
	_, err = OpenSubscription(ctx, input)
	require.ErrorContains(t, err, "forced subscription quota failure")
	require.Equal(t, dao.WalletBalance{Remaining: 2_000_000}, walletForTest(t, db, user.ID))
	var count int64
	require.NoError(t, db.Model(&models.FundingSource{}).Where("is_wallet = 0").Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Exec("DROP TRIGGER fail_subscription_quota").Error)
	start := make(chan struct{})
	chargeResult, purchaseResult := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		_, err := CommitCharge(ctx, ChargeInput{RequestID: "dispatched-api", Request: corebilling.Request{UserID: user.ID, Kind: corebilling.RequestAPI, StartedAt: at, Pricing: corebilling.Pricing{PricePerCall: 100_000}}, Usage: corebilling.Usage{Dispatched: true}})
		chargeResult <- err
	}()
	go func() { <-start; _, err := OpenSubscription(ctx, input); purchaseResult <- err }()
	close(start)
	require.NoError(t, <-chargeResult)
	err = <-purchaseResult
	require.NoError(t, db.Model(&models.FundingSource{}).Where("is_wallet = 0").Count(&count).Error)
	if err == nil {
		require.EqualValues(t, 1, count)
		require.Equal(t, dao.WalletBalance{Remaining: -100_000, Used: 2_100_000}, walletForTest(t, db, user.ID))
	} else {
		require.ErrorIs(t, err, ErrInsufficientQuota)
		require.Zero(t, count)
		require.Equal(t, dao.WalletBalance{Remaining: 1_900_000, Used: 100_000}, walletForTest(t, db, user.ID))
	}
	require.NoError(t, db.Model(&models.BillingLog{}).Count(&count).Error)
	require.Zero(t, count)
}
