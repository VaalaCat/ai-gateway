package billing

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/logqueue"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/deliveryqueue"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type recordingLogQueue struct {
	result  deliveryqueue.EnqueueResult
	batches []logqueue.LogBatch
}

func (q *recordingLogQueue) Enqueue(batch logqueue.LogBatch) deliveryqueue.EnqueueResult {
	q.batches = append(q.batches, batch)
	return q.result
}

func TestLogFundingSourceForModel(t *testing.T) {
	core, application := setupTestDB(t)
	logs, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "log.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlLogs, err := logs.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlLogs.Close()) })
	require.NoError(t, models.MigrateLogDB(logs))
	require.NoError(t, core.Create(&models.User{ID: 1, Username: "funding-model"}).Error)
	require.NoError(t, core.Create(&models.ModelConfig{ModelName: "priced", InputPrice: 1}).Error)
	require.NoError(t, core.Create(&models.FundingSource{ID: 10, UserID: 1, Name: "钱包", IsWallet: true}).Error)
	mutation := dao.NewAdminMutation(dao.NewContext(application)).Billing()
	spec := corebilling.QuotaSpec{Metric: corebilling.MetricBilledCost, Limit: 1000, Period: corebilling.Period{Kind: corebilling.PeriodLifetime}}
	require.NoError(t, mutation.CreateQuota(&corebilling.Quota{OwnerType: corebilling.OwnerFundingSource, OwnerID: 10, QuotaSpec: spec}))
	spec.Limit = 100
	require.NoError(t, mutation.CreateFundingSource(&models.FundingSource{ID: 11, UserID: 1, PlanID: 1, Name: "Pro", Priority: 1}, []corebilling.QuotaSpec{spec}))
	bus := eventbus.NewMemoryBus()
	t.Cleanup(func() { _ = bus.Close() })
	queue := &recordingLogQueue{result: deliveryqueue.EnqueueResult{Accepted: true}}
	settler := NewCoreFactSettler(application, bus, zap.NewNop(), queue)
	entry := protocol.UsageLogEntry{RequestID: "package", UserID: 1, ModelName: "priced", PromptTokens: 1000, Status: 1, Timestamp: time.Now().Unix()}
	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	require.NoError(t, core.Model(&models.FundingSource{}).Where("id = ?", 11).Update("name", "Renamed").Error)
	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	require.Len(t, queue.batches, 1)
	entry.RequestID = "wallet"
	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	entry.RequestID, entry.ProviderDispatchKnown = "no-source", true
	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	require.Len(t, queue.batches, 3)
	writer := &logqueue.LogBatchWriter{DBFinder: func() *gorm.DB { return logs }}
	require.NoError(t, writer.Write(t.Context(), queue.batches))
	require.NoError(t, writer.Write(t.Context(), queue.batches[:1]))
	var rows []struct {
		RequestID         string
		FundingSourceID   uint
		FundingSourceName string
		PlanID            uint
	}
	require.NoError(t, logs.Model(&models.RequestLog{}).Select("request_id, funding_source_id, funding_source_name, plan_id").Order("request_id").Find(&rows).Error)
	require.Len(t, rows, 3)
	require.Equal(t, []any{"no-source", uint(0), "", uint(0)}, []any{rows[0].RequestID, rows[0].FundingSourceID, rows[0].FundingSourceName, rows[0].PlanID})
	require.Equal(t, []any{"package", uint(11), "Pro", uint(1)}, []any{rows[1].RequestID, rows[1].FundingSourceID, rows[1].FundingSourceName, rows[1].PlanID})
	require.Equal(t, []any{"wallet", uint(10), "钱包", uint(0)}, []any{rows[2].RequestID, rows[2].FundingSourceID, rows[2].FundingSourceName, rows[2].PlanID})
	require.Equal(t, dao.WalletBalance{Remaining: 900, Used: 100}, walletForTest(t, core, 1))
	var used int64
	require.NoError(t, core.Raw("SELECT u.used FROM quota_usages u JOIN quotas q ON q.id = u.quota_id WHERE q.owner_type = 'funding_source' AND q.owner_id = 11").Row().Scan(&used))
	require.EqualValues(t, 100, used)
}

func TestSettlerCommitsBillingLogAndQuotaInOneCoreTransaction(t *testing.T) {
	t.Run("commits both", func(t *testing.T) {
		db, appProv := setupTestDB(t)
		require.NoError(t, db.Create(&models.User{ID: 1, Username: "atomic", Password: "x", Quota: 1000}).Error)
		seedSettlementWallet(t, db, 1, 1000)
		require.NoError(t, db.Create(&models.ModelConfig{ModelName: "m", InputPrice: 1, Status: 1}).Error)
		queue := &recordingLogQueue{result: deliveryqueue.EnqueueResult{Accepted: true}}
		require.NoError(t, db.Migrator().DropTable(
			&models.BillingHourlyBucket{}, &models.TokenDailyBilling{}, &models.ChannelDailyBilling{},
			&models.BillingProjectionReceipt{}, &models.BillingProjectionBaseline{},
		))
		settler := NewCoreFactSettler(appProv, eventbus.NewMemoryBus(), zap.NewNop(), queue)

		err := settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{{
			RequestID: "atomic-ok", UserID: 1, ModelName: "m", PromptTokens: 1_000,
			Status: 1, Timestamp: time.Now().Unix(),
		}})
		require.NoError(t, err)

		var fact models.BillingLog
		require.NoError(t, db.Where("request_id = ?", "atomic-ok").First(&fact).Error)
		require.EqualValues(t, 900, walletForTest(t, db, 1).Remaining)
		require.Len(t, queue.batches, 1)
		require.Equal(t, "atomic-ok", queue.batches[0].Request.RequestID)
	})

	t.Run("rolls back both", func(t *testing.T) {
		db, appProv := setupTestDB(t)
		require.NoError(t, db.Create(&models.User{ID: 1, Username: "rollback", Password: "x", Quota: 1000}).Error)
		seedSettlementWallet(t, db, 1, 1000)
		require.NoError(t, db.Create(&models.ModelConfig{ModelName: "m", InputPrice: 1, Status: 1}).Error)
		require.NoError(t, db.Exec(`CREATE TRIGGER fail_billing_insert BEFORE INSERT ON billing_logs BEGIN SELECT RAISE(ABORT, 'forced billing failure'); END`).Error)
		queue := &recordingLogQueue{}
		settler := NewCoreFactSettler(appProv, eventbus.NewMemoryBus(), zap.NewNop(), queue)

		err := settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{{
			RequestID: "atomic-fail", UserID: 1, ModelName: "m", PromptTokens: 1_000,
			Status: 1, Timestamp: time.Now().Unix(),
		}})
		require.Error(t, err)

		require.Equal(t, int64(1000), walletForTest(t, db, 1).Remaining)
		require.Empty(t, queue.batches)
	})

	t.Run("deleted user keeps price without funding", func(t *testing.T) {
		db, appProv := setupTestDB(t)
		require.NoError(t, db.Create(&models.ModelConfig{ModelName: "m", InputPrice: 1, Status: 1}).Error)
		queue := &recordingLogQueue{}
		settler := NewCoreFactSettler(appProv, eventbus.NewMemoryBus(), zap.NewNop(), queue)

		err := settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{{
			RequestID: "quota-fail", UserID: 99, ModelName: "m", PromptTokens: 1_000, Status: 1,
		}})
		require.NoError(t, err)
		var fact models.BillingLog
		require.NoError(t, db.First(&fact).Error)
		require.EqualValues(t, 100, fact.TotalCost)
		require.Zero(t, fact.FundingSourceID)
		require.Len(t, queue.batches, 1)
	})
}

func TestChargeLogUnavailable(t *testing.T) {
	db, appProv := setupTestDB(t)
	require.NoError(t, db.Create(&models.User{ID: 1, Username: "drop", Password: "x", Quota: 1000}).Error)
	seedSettlementWallet(t, db, 1, 1000)
	queue := &recordingLogQueue{result: deliveryqueue.EnqueueResult{Dropped: true, Error: "full"}}
	require.NoError(t, db.Create(&models.ModelConfig{ModelName: "m", InputPrice: 1}).Error)
	bus := eventbus.NewMemoryBus()
	defer bus.Close()
	var updates atomic.Int64
	_, err := events.Subscribe(bus, events.QuotaUsagesSyncTopic, func(context.Context, protocol.QuotaUsagesSync) error {
		updates.Add(1)
		return nil
	})
	require.NoError(t, err)
	settler := NewCoreFactSettler(appProv, bus, zap.NewNop(), queue)
	entry := protocol.UsageLogEntry{RequestID: "drop-after-commit", UserID: 1, ModelName: "m", PromptTokens: 1000}
	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	err = settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry})
	require.EqualValues(t, 900, walletForTest(t, db, 1).Remaining)
	require.NoError(t, err)
	require.Equal(t, int64(1), countRows(t, db, &models.BillingLog{}))
	require.Len(t, queue.batches, 1)
	require.Eventually(t, func() bool { return updates.Load() == 1 }, time.Second, time.Millisecond)
	require.NoError(t, db.Exec(`CREATE TRIGGER reject_model_usage BEFORE INSERT ON quota_usages BEGIN SELECT RAISE(ABORT, 'core unavailable'); END`).Error)
	entry.RequestID = "core-failed"
	require.Error(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	require.EqualValues(t, 1, updates.Load())
	require.EqualValues(t, 1, countRows(t, db, &models.BillingLog{}))
	require.EqualValues(t, 900, walletForTest(t, db, 1).Remaining)
}

func TestSettlerUsesCommittedBillingTimestampForLogBatch(t *testing.T) {
	_, appProv := setupTestDB(t)
	queue := &recordingLogQueue{result: deliveryqueue.EnqueueResult{Accepted: true}}
	settler := NewCoreFactSettler(appProv, eventbus.NewMemoryBus(), zap.NewNop(), queue)

	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{{RequestID: "zero-time", Status: 1}}))
	require.Len(t, queue.batches, 1)
	require.Greater(t, queue.batches[0].Request.CreatedAt, int64(0))
	require.NotEqual(t, "1970-01-01", queue.batches[0].Hourly[0].Date)
}

func TestSettlerDuplicateRequestDoesNotDeductOrDeliverTwice(t *testing.T) {
	db, appProv := setupTestDB(t)
	require.NoError(t, db.Create(&models.User{ID: 1, Username: "duplicate", Password: "x", Quota: 1000}).Error)
	seedSettlementWallet(t, db, 1, 1000)
	require.NoError(t, db.Create(&models.ModelConfig{ModelName: "m", InputPrice: 1, Status: 1}).Error)
	queue := &recordingLogQueue{result: deliveryqueue.EnqueueResult{Accepted: true}}
	settler := NewCoreFactSettler(appProv, eventbus.NewMemoryBus(), zap.NewNop(), queue)
	entry := protocol.UsageLogEntry{RequestID: "same", UserID: 1, ModelName: "m", PromptTokens: 1_000, Status: 1}

	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))
	require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{entry}))

	require.EqualValues(t, 900, walletForTest(t, db, 1).Remaining)
	require.Equal(t, int64(1), countRows(t, db, &models.BillingLog{}))
	require.Len(t, queue.batches, 1)
}

func TestSettlerPreservesRawCostForFreeAndBYOKBillingFacts(t *testing.T) {
	for _, test := range []struct {
		name  string
		entry protocol.UsageLogEntry
	}{
		{name: "free channel", entry: protocol.UsageLogEntry{RequestID: "free-raw", UserID: 1, ModelName: "m", PromptTokens: 1_000, Free: true, Status: 1}},
		{name: "BYOK free mode", entry: protocol.UsageLogEntry{RequestID: "byok-raw", UserID: 1, ModelName: "m", PromptTokens: 1_000, OwnerType: "private", PrivateChannelID: 9, Status: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, appProv := setupTestDB(t)
			require.NoError(t, db.Create(&models.User{ID: 1, Username: test.name, Password: "x", Quota: 1000}).Error)
			require.NoError(t, db.Create(&models.ModelConfig{ModelName: "m", InputPrice: 1, Status: 1}).Error)
			settler := NewCoreFactSettler(appProv, eventbus.NewMemoryBus(), zap.NewNop(), &recordingLogQueue{result: deliveryqueue.EnqueueResult{Accepted: true}})

			require.NoError(t, settler.SettleBatch(t.Context(), "agent", []protocol.UsageLogEntry{test.entry}))
			var fact models.BillingLog
			require.NoError(t, db.Where("request_id = ?", test.entry.RequestID).First(&fact).Error)
			require.Zero(t, fact.TotalCost)
			require.Equal(t, int64(100), fact.RawTotal())
			require.NotNil(t, fact.BillingFactor)
			require.Zero(t, *fact.BillingFactor)
		})
	}
}

func countRows(t *testing.T, db interface{ Model(any) *gorm.DB }, model any) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(model).Count(&count).Error)
	return count
}
