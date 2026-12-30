package database_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/database"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func TestMigrateBillingWallet(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "core.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, models.MigrateCoreDB(db))
	require.NoError(t, db.Exec("ALTER TABLE users ADD COLUMN quota INTEGER DEFAULT 0").Error)
	require.NoError(t, db.Exec("ALTER TABLE users ADD COLUMN used_quota INTEGER DEFAULT 0").Error)
	require.NoError(t, db.Exec("INSERT INTO users(id, username, quota, used_quota) VALUES (1,'one',8000000,2000000),(2,'two',-300000,500000)").Error)
	application := app.NewApplication()
	application.SetCoreDB(db)
	q := dao.NewAdminQuery(dao.NewContext(application)).Billing()
	for range 2 {
		require.NoError(t, database.MigrateBilling(t.Context(), db, nil, nil))
		got, err := q.WalletBalances([]uint{1, 2})
		require.NoError(t, err)
		require.Equal(t, dao.WalletBalance{Remaining: 8000000, Used: 2000000}, got[1])
		require.Equal(t, dao.WalletBalance{Remaining: -300000, Used: 500000}, got[2])
		var count int64
		require.NoError(t, db.Model(&models.FundingSource{}).Count(&count).Error)
		require.EqualValues(t, 2, count)
		require.NoError(t, db.Exec("UPDATE users SET quota=0, used_quota=0").Error)
	}
}

func TestChannelQuotaMigration(t *testing.T) {
	core := channelMigrationDB(t, "core")
	logs := channelMigrationDB(t, "logs")
	require.NoError(t, models.MigrateCoreDB(core))
	require.NoError(t, logs.AutoMigrate(&models.ChannelDailyBilling{}))
	now := time.Now().UTC()
	ch := models.Channel{ChannelCore: models.ChannelCore{Name: "legacy"}}
	require.NoError(t, core.Create(&ch).Error)
	limit := models.ChannelLimit{DisableAt: now.Add(time.Hour).Unix(), Rules: []models.LimitRule{
		{Metric: "calls", Window: "lifetime", Threshold: 100}, {Metric: "cost", Window: "daily", Threshold: 200},
		{Metric: "cost", Window: "weekly", Threshold: 300, CostBasis: "billed"}, {Metric: "calls", Window: "monthly", Threshold: 400},
		{Metric: "calls", Window: "rolling_days", Days: 7, Threshold: 500},
	}}
	require.NoError(t, core.Table("channels").Where("id = ?", ch.ID).UpdateColumn("limit", datatypes.NewJSONType(limit)).Error)
	require.NoError(t, logs.Create(&[]models.ChannelDailyBilling{
		{Date: now.Format("2006-01-02"), ChannelID: ch.ID, RequestCount: 3, TotalCost: 7, RawCost: 11},
		{Date: now.AddDate(0, 0, -40).Format("2006-01-02"), ChannelID: ch.ID, RequestCount: 2, TotalCost: 2, RawCost: 2},
		{Date: now.Format("2006-01-02"), ChannelID: ch.ID, PrivateChannelID: 1, RequestCount: 100, TotalCost: 100, RawCost: 100},
	}).Error)
	observed, entries := observer.New(zap.WarnLevel)
	logger := zap.New(observed)
	for range 2 {
		require.NoError(t, database.MigrateBilling(t.Context(), core, logs, logger))
	}
	var rules []models.Quota
	require.NoError(t, core.Order("id").Find(&rules).Error)
	require.Len(t, rules, 4)
	for i, want := range []struct {
		metric, period string
		limit, used    int64
	}{{"calls", "lifetime", 100, 5}, {"raw_cost", "daily", 200, 11}, {"billed_cost", "weekly", 300, 7}, {"calls", "monthly", 400, 3}} {
		rule := rules[i]
		require.Equal(t, "channel", string(rule.OwnerType))
		require.Equal(t, ch.ID, rule.OwnerID)
		require.Equal(t, want.metric, string(rule.Metric))
		require.Equal(t, want.period, string(rule.PeriodKind))
		require.Equal(t, want.limit, rule.Limit)
		var usage models.QuotaUsage
		require.NoError(t, core.Where("quota_id = ?", rule.ID).Take(&usage).Error)
		require.Equal(t, want.used, usage.Used)
	}
	var cutoff int64
	require.NoError(t, core.Raw("SELECT disable_at FROM channels WHERE id = ?", ch.ID).Scan(&cutoff).Error)
	require.Equal(t, limit.DisableAt, cutoff)
	require.Len(t, entries.All(), 1)
	other := models.Channel{ChannelCore: models.ChannelCore{Name: "offline log"}}
	require.NoError(t, core.Create(&other).Error)
	require.NoError(t, core.Table("channels").Where("id = ?", other.ID).UpdateColumn("limit", datatypes.NewJSONType(models.ChannelLimit{Rules: limit.Rules[:1]})).Error)
	require.NoError(t, database.MigrateBilling(t.Context(), core, nil, logger))
	var count int64
	require.NoError(t, core.Model(&models.Quota{}).Where("owner_id = ?", other.ID).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.Len(t, entries.All(), 2)
}

func TestChannelDisableOwnership(t *testing.T) {
	core := channelMigrationDB(t, "core")
	require.NoError(t, models.MigrateCoreDB(core))
	now := time.Now().Unix()
	for _, tc := range []struct {
		reason           string
		tripped, autoBan bool
		cutoff           int64
		want             int
	}{
		{"calls/daily", true, false, 0, 1}, {"", false, false, 0, 0}, {"calls/daily", true, true, 0, 0},
		{"unknown", true, false, 0, 0}, {"cutoff", true, false, now - 1, 0}, {"calls/rolling_days", true, false, 0, 0},
	} {
		ch := models.Channel{ChannelCore: models.ChannelCore{Name: tc.reason}}
		require.NoError(t, core.Create(&ch).Error)
		limit := models.ChannelLimit{DisableAt: tc.cutoff, Rules: []models.LimitRule{{Metric: "calls", Window: "daily", Threshold: 10}, {Metric: "calls", Window: "rolling_days", Days: 7, Threshold: 12}}}
		state := models.ChannelDisableState{Tripped: tc.tripped, Reason: tc.reason, TrippedAt: now - 10, AutoRecover: tc.reason != "cutoff"}
		require.NoError(t, core.Table("channels").Where("id = ?", ch.ID).Updates(map[string]any{"status": 0, "limit": datatypes.NewJSONType(limit), "limit_state": datatypes.NewJSONType(state), "auto_ban_state": datatypes.NewJSONType(models.ChannelDisableState{Tripped: tc.autoBan})}).Error)
		require.NoError(t, database.MigrateBilling(t.Context(), core, nil, nil))
		require.NoError(t, core.First(&ch, ch.ID).Error)
		require.Equal(t, tc.want, ch.Status, tc.reason)
	}
}

func channelMigrationDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name+".db")), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sql.Close() })
	return db
}
