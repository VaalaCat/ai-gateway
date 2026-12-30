package apiusage

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/logqueue"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/apiattempt"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/deliveryqueue"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type apiServiceFinderStub struct {
	service *models.APIService
}

type apiUsageTestApp struct{ db *gorm.DB }

func (a apiUsageTestApp) GetCoreDB() *gorm.DB { return a.db }
func (a apiUsageTestApp) GetLogDB() *gorm.DB  { return a.db }
func (apiUsageTestApp) GetDatabaseLayoutMode() app.DatabaseLayoutMode {
	return app.DatabaseLayoutLegacySingle
}

type recordingAPILogQueue struct{ batches []logqueue.LogBatch }

func (q *recordingAPILogQueue) Enqueue(batch logqueue.LogBatch) deliveryqueue.EnqueueResult {
	q.batches = append(q.batches, batch)
	return deliveryqueue.EnqueueResult{Accepted: true}
}

func newAPIUsageSettlerFixture(t *testing.T) (apiUsageTestApp, *eventbus.MemoryBus, *recordingAPILogQueue) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, models.MigrateCoreDB(db))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	bus := eventbus.NewMemoryBus()
	t.Cleanup(func() { _ = bus.Close() })
	return apiUsageTestApp{db: db}, bus, &recordingAPILogQueue{}
}

func (f apiServiceFinderStub) FindByID(context.Context, uint) (*models.APIService, error) {
	return f.service, nil
}

// Production break caught: the current service price must be charged only
// after a provider dispatch is both known and true; unknown and false reports
// must never consume quota even when their service has a non-zero price.
func TestAPIUsageSettlerChargesCurrentPriceOnlyWhenDispatchKnownAndTrue(t *testing.T) {
	settler := NewAPIUsageSettler(apiServiceFinderStub{service: &models.APIService{
		ID:           42,
		PricePerCall: 12345,
	}})

	for _, tt := range []struct {
		name                  string
		providerDispatchKnown bool
		providerDispatched    bool
		wantQuota             int64
	}{
		{name: "dispatch unknown", providerDispatched: true, wantQuota: 0},
		{name: "dispatch known but not sent", providerDispatchKnown: true, wantQuota: 0},
		{name: "dispatch known and sent", providerDispatchKnown: true, providerDispatched: true, wantQuota: 12345},
	} {
		t.Run(tt.name, func(t *testing.T) {
			usage, err := settler.Settle(context.Background(), protocol.APIUsageEntry{
				RequestID:             "request-" + tt.name,
				APIServiceID:          42,
				SourceAgentID:         "source-agent",
				ProviderDispatchKnown: tt.providerDispatchKnown,
				ProviderDispatched:    tt.providerDispatched,
			})

			require.NoError(t, err)
			require.Equal(t, tt.wantQuota, usage.Quota)
			require.Equal(t, "source-agent", usage.SourceAgentID)
		})
	}
}

// Production break caught: a free API service must produce the normal typed
// audit log while leaving the user's quota unchanged.
func TestAPIUsageSettlerFreeServiceWritesLogWithoutQuotaMutation(t *testing.T) {
	app, bus, logs := newAPIUsageSettlerFixture(t)
	user := models.User{Username: "free-user", Password: "x", Status: consts.StatusEnabled, Quota: 100}
	require.NoError(t, app.db.Create(&user).Error)
	seedAPIWallet(t, app, user.ID, 100)
	service := models.APIService{Slug: "free-api", Name: "Free API", PricePerCall: 0, Status: consts.StatusEnabled}
	require.NoError(t, app.db.Create(&service).Error)
	settler := NewMasterAPIUsageSettler(app, bus, zap.NewNop(), logs)
	_, err := settler.Settle(t.Context(), protocol.APIUsageEntry{RequestID: "free-request", UserID: user.ID, APIServiceID: service.ID, SourceAgentID: "source", ProviderDispatchKnown: true, ProviderDispatched: true})
	require.NoError(t, err)
	require.Equal(t, dao.WalletBalance{Remaining: 100}, apiWalletForTest(t, app, user.ID))
	require.Len(t, logs.batches, 1)
	require.Zero(t, logs.batches[0].APIRequest.TotalCost)
}

// Production break caught: a deleted service must never guess an old price;
// its audit row is zero-priced, marks independent settlement absence, and
// retains the execution ErrorStage reported by the Agent.
func TestAPIUsageSettlerMissingServiceLogsZeroPriceSnapshot(t *testing.T) {
	app, bus, logs := newAPIUsageSettlerFixture(t)
	settler := NewMasterAPIUsageSettler(app, bus, zap.NewNop(), logs)
	_, err := settler.Settle(t.Context(), protocol.APIUsageEntry{RequestID: "missing-request", APIServiceID: 999, SourceAgentID: "source", ErrorStage: "upstream_timeout", ProviderDispatchKnown: true, ProviderDispatched: true})
	require.NoError(t, err)
	require.Len(t, logs.batches, 1)
	row := logs.batches[0].APIRequest
	require.Zero(t, row.UnitPrice)
	require.True(t, row.ServiceMissingAtSettlement)
	require.Equal(t, "upstream_timeout", row.ErrorStage)
}

// 欠费只记钱包，不停用 Token；累计值发回来源。
func TestAPIUsageSettlerPublishesCommittedUsageAndKeepsTokenEnabled(t *testing.T) {
	app, bus, logs := newAPIUsageSettlerFixture(t)
	user := models.User{Username: "paid-user", Password: "x", Status: consts.StatusEnabled, Quota: 5}
	require.NoError(t, app.db.Create(&user).Error)
	seedAPIWallet(t, app, user.ID, 5)
	token := models.Token{UserID: user.ID, Key: "sk-api-paid", Name: "paid", Status: consts.StatusEnabled}
	require.NoError(t, app.db.Create(&token).Error)
	service := models.APIService{Slug: "paid-api", Name: "Paid API", PricePerCall: 10, Status: consts.StatusEnabled}
	require.NoError(t, app.db.Create(&service).Error)
	syncs := make(chan protocol.QuotaUsagesSync, 1)
	_, err := events.Subscribe(bus, events.QuotaUsagesSyncTopic, func(_ context.Context, value protocol.QuotaUsagesSync) error { syncs <- value; return nil })
	require.NoError(t, err)
	settler := NewMasterAPIUsageSettler(app, bus, zap.NewNop(), logs)
	_, err = settler.Settle(t.Context(), protocol.APIUsageEntry{RequestID: "paid-request", UserID: user.ID, TokenID: token.ID, APIServiceID: service.ID, SourceAgentID: "source-agent", ProviderDispatchKnown: true, ProviderDispatched: true})
	require.NoError(t, err)
	update := <-syncs
	require.Equal(t, "source-agent", update.AgentID)
	require.Len(t, update.Usages, 1)
	require.EqualValues(t, 10, update.Usages[0].Used)
	require.Equal(t, dao.WalletBalance{Remaining: -5, Used: 10}, apiWalletForTest(t, app, user.ID))
	require.NoError(t, app.db.First(&token, token.ID).Error)
	require.Equal(t, consts.StatusEnabled, token.Status)
}

// Production break caught: a Log DB reconnect must replay the typed API batch
// only; it must not call Settle again or repeat the already-committed quota
// deduction while the log database is unavailable.
func TestAPILogDeliveryRetriesSplitDBFailureWithoutBlockingSettler(t *testing.T) {
	app, bus, _ := newAPIUsageSettlerFixture(t)
	user := models.User{Username: "reconnect-user", Password: "x", Status: consts.StatusEnabled, Quota: 100}
	require.NoError(t, app.db.Create(&user).Error)
	seedAPIWallet(t, app, user.ID, 100)
	service := models.APIService{Slug: "reconnect-api", Name: "Reconnect API", PricePerCall: 10, Status: consts.StatusEnabled}
	require.NoError(t, app.db.Create(&service).Error)
	logDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := logDB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, models.MigrateLogDB(logDB))
	var current atomic.Pointer[gorm.DB]
	var opens atomic.Int32
	worker := logqueue.NewLogDeliveryWorker(logqueue.WorkerOptions{
		Writer: &logqueue.LogBatchWriter{DBFinder: current.Load},
		Connector: logqueue.DatabaseConnectorFunc(func(context.Context) (*gorm.DB, error) {
			if opens.Add(1) == 1 {
				return nil, errors.New("log db offline")
			}
			return logDB, nil
		}),
		Handoff: current.Swap, SnapshotPath: filepath.Join(t.TempDir(), "api-log.snapshot.gz"), PollInterval: time.Millisecond, RetryBase: time.Millisecond, RetryMax: 2 * time.Millisecond,
	})
	require.NoError(t, worker.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, worker.Stop(context.Background())) })
	settler := NewMasterAPIUsageSettler(app, bus, zap.NewNop(), worker)
	_, err = settler.Settle(t.Context(), protocol.APIUsageEntry{RequestID: "reconnect-request", UserID: user.ID, APIServiceID: service.ID, SourceAgentID: "source", ProviderDispatchKnown: true, ProviderDispatched: true, Trace: &apiattempt.APIExecutionTrace{RequestBody: &apiattempt.APIBodyCapture{Captured: true, Data: "body"}}})
	require.NoError(t, err)
	require.EqualValues(t, 90, apiWalletForTest(t, app, user.ID).Remaining)
	require.Eventually(t, func() bool {
		var row models.APIRequestLog
		return logDB.Where("request_id = ?", "reconnect-request").First(&row).Error == nil
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 90, apiWalletForTest(t, app, user.ID).Remaining)
	var traces int64
	require.NoError(t, logDB.Model(&models.APIRequestTrace{}).Where("request_id = ?", "reconnect-request").Count(&traces).Error)
	require.Equal(t, int64(1), traces)
}

func TestLogFundingSourceForAPI(t *testing.T) {
	application, bus, queue := newAPIUsageSettlerFixture(t)
	core := application.db
	logs, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "log.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlLogs, err := logs.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlLogs.Close()) })
	require.NoError(t, models.MigrateLogDB(logs))
	require.NoError(t, core.Create(&models.User{ID: 1, Username: "funding-api"}).Error)
	service := models.APIService{Slug: "funding-api", Name: "Funding API", PricePerCall: 100}
	require.NoError(t, core.Create(&service).Error)
	require.NoError(t, core.Create(&models.FundingSource{ID: 10, UserID: 1, Name: "钱包", IsWallet: true}).Error)
	mutation := dao.NewAdminMutation(dao.NewContext(application)).Billing()
	spec := corebilling.QuotaSpec{Metric: corebilling.MetricBilledCost, Limit: 1000, Period: corebilling.Period{Kind: corebilling.PeriodLifetime}}
	require.NoError(t, mutation.CreateQuota(&corebilling.Quota{OwnerType: corebilling.OwnerFundingSource, OwnerID: 10, QuotaSpec: spec}))
	spec.Limit = 100
	require.NoError(t, mutation.CreateFundingSource(&models.FundingSource{ID: 11, UserID: 1, PlanID: 1, Name: "Pro", Priority: 1}, []corebilling.QuotaSpec{spec}))
	settler := NewMasterAPIUsageSettler(application, bus, zap.NewNop(), queue)
	entry := protocol.APIUsageEntry{RequestID: "package", UserID: 1, APIServiceID: service.ID, ProviderDispatchKnown: true, ProviderDispatched: true, Timestamp: time.Now().Unix()}
	settle := func() {
		_, err := settler.Settle(t.Context(), entry)
		require.NoError(t, err)
	}
	settle()
	require.NoError(t, core.Model(&models.FundingSource{}).Where("id = ?", 11).Update("name", "Renamed").Error)
	settle()
	require.Len(t, queue.batches, 1)
	entry.RequestID = "wallet"
	settle()
	entry.RequestID, entry.ProviderDispatched = "no-source", false
	settle()
	require.Len(t, queue.batches, 3)
	writer := &logqueue.LogBatchWriter{DBFinder: func() *gorm.DB { return logs }}
	require.NoError(t, writer.Write(t.Context(), queue.batches))
	require.NoError(t, writer.Write(t.Context(), queue.batches[:1]))
	type logSource struct {
		RequestID         string
		FundingSourceID   uint
		FundingSourceName string
		PlanID            uint
	}
	var rows []logSource
	require.NoError(t, logs.Model(&models.APIRequestLog{}).Select("request_id, funding_source_id, funding_source_name, plan_id").Order("request_id").Find(&rows).Error)
	require.Equal(t, []logSource{{"no-source", 0, "", 0}, {"package", 11, "Pro", 1}, {"wallet", 10, "钱包", 0}}, rows)
	require.Equal(t, dao.WalletBalance{Remaining: 900, Used: 100}, apiWalletForTest(t, application, 1))
	var used int64
	require.NoError(t, core.Raw("SELECT u.used FROM quota_usages u JOIN quotas q ON q.id = u.quota_id WHERE q.owner_type = 'funding_source' AND q.owner_id = 11").Row().Scan(&used))
	require.EqualValues(t, 100, used)
}

func seedAPIWallet(t *testing.T, application apiUsageTestApp, userID uint, limit int64) {
	t.Helper()
	_, err := dao.NewAdminMutation(dao.NewContext(application)).Billing().EnsureWallet(userID, limit, 0)
	require.NoError(t, err)
}

func apiWalletForTest(t *testing.T, application apiUsageTestApp, userID uint) dao.WalletBalance {
	t.Helper()
	balances, err := dao.NewAdminQuery(dao.NewContext(application)).Billing().WalletBalances([]uint{userID})
	require.NoError(t, err)
	balance, ok := balances[userID]
	require.True(t, ok)
	return balance
}
