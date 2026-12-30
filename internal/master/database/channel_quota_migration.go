package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type billingChannelMigration struct {
	ChannelID uint `gorm:"primaryKey;autoIncrement:false"`
}

func migrateChannelQuotas(ctx context.Context, core, logDB *gorm.DB, logger *zap.Logger) error {
	// 1. 读取尚未导入旧规则或旧截止时间的公共渠道。
	db := core.WithContext(ctx)
	if err := db.AutoMigrate(&billingChannelMigration{}); err != nil {
		return err
	}
	if !db.Migrator().HasColumn(&models.Channel{}, "Limit") {
		return nil
	}
	now := time.Now().UTC()
	var channels []models.Channel
	if err := db.Where("`limit` IS NOT NULL AND `limit` NOT IN ('','{}','null') AND NOT EXISTS (SELECT 1 FROM billing_channel_migrations WHERE channel_id = channels.id)").Order("id").Find(&channels).Error; err != nil {
		return err
	}
	if len(channels) == 0 {
		return nil
	}
	// 单库刚拆分时，历史任务还没把日汇总填到新日志库。
	usageDB, usageErr, closeUsageDB := channelQuotaUsageDB(ctx, db, logDB)
	if closeUsageDB != nil {
		defer closeUsageDB()
	}
	for _, channel := range channels {
		limit := channel.Limit.Data()
		if limit.DisableAt == 0 && len(limit.Rules) == 0 {
			continue
		}
		var rows []models.Quota
		var usages []models.QuotaUsage
		var sourceErr error
		canRestore := false
		// 2. 不重放历史，只取每条可迁规则当前窗口的旧日汇总。
		for _, rule := range limit.Rules {
			if rule.Window == models.LimitWindowRollingDays {
				if logger != nil {
					logger.Warn("旧渠道滚动额度需要手工重配", zap.Uint("channel_id", channel.ID), zap.Int("days", rule.Days), zap.Int64("threshold", rule.Threshold), zap.String("metric", rule.Metric))
				}
				continue
			}
			spec, ok := rule.QuotaSpec()
			if !ok {
				if logger != nil {
					logger.Warn("旧渠道额度无法迁移", zap.Uint("channel_id", channel.ID), zap.String("window", rule.Window), zap.String("metric", rule.Metric))
				}
				continue
			}
			state := channel.LimitState.Data()
			if state.Tripped && state.TrippedAt > 0 && state.Reason == rule.Metric+"/"+rule.Window && state.AutoRecover == (rule.Window != models.LimitWindowLifetime) {
				canRestore = true
			}
			start := spec.Period.StartAt(now)
			rows = append(rows, models.Quota{OwnerType: billing.OwnerChannel, OwnerID: channel.ID, Metric: spec.Metric, Limit: spec.Limit, PeriodKind: spec.Period.Kind, PeriodTimezone: "UTC"})
			usage := models.QuotaUsage{PeriodStart: start, Metric: spec.Metric}
			if usageErr != nil {
				sourceErr = usageErr
			} else {
				window := models.ChannelWindowFilter{Kind: "all"}
				if spec.Period.Kind != billing.PeriodLifetime {
					window.Kind = "since"
					window.SinceDate = time.Unix(start, 0).UTC().Format("2006-01-02")
				}
				if spec.Period.Kind == billing.PeriodMonthly {
					window.Kind = "month"
					window.MonthPrefix = now.Format("2006-01")
				}
				totals, err := models.ReadChannelWindowUsage(usageDB.WithContext(ctx), channel.ID, window)
				if err != nil {
					sourceErr = err
				} else {
					switch spec.Metric {
					case billing.MetricCalls:
						usage.Used = totals.Calls
					case billing.MetricRawCost:
						usage.Used = totals.RawCost
					case billing.MetricBilledCost:
						usage.Used = totals.BilledCost
					}
				}
			}
			usages = append(usages, usage)
		}
		if sourceErr != nil && logger != nil {
			logger.Warn("旧渠道当前周期用量可能少计", zap.Uint("channel_id", channel.ID), zap.Error(sourceErr))
		}
		// 3. 同事务写新规则、用量、截止与迁移进度。
		if err := db.Transaction(func(tx *gorm.DB) error {
			for i := range rows {
				if err := tx.Create(&rows[i]).Error; err != nil {
					return err
				}
				if usages[i].Used != 0 {
					usages[i].QuotaID = rows[i].ID
					if err := tx.Create(&usages[i]).Error; err != nil {
						return err
					}
				}
			}
			updates := map[string]any{}
			if limit.DisableAt > 0 {
				updates["disable_at"] = limit.DisableAt
			}
			if channel.Status == 0 && canRestore && !channel.AutoBanState.Data().Tripped && (limit.DisableAt <= 0 || now.Unix() < limit.DisableAt) {
				updates["status"] = 1
				updates["limit_state"] = datatypes.NewJSONType(models.ChannelDisableState{})
			}
			if len(updates) > 0 {
				if err := tx.Table("channels").Where("id = ?", channel.ID).UpdateColumns(updates).Error; err != nil {
					return err
				}
			}
			return tx.Create(&billingChannelMigration{ChannelID: channel.ID}).Error
		}); err != nil {
			return fmt.Errorf("migrate quotas for channel %d: %w", channel.ID, err)
		}
	}
	return nil
}

// channelQuotaUsageDB 在新日志库没有日汇总时选择旧单库；两个库的已有用量不相加。
func channelQuotaUsageDB(ctx context.Context, core, logDB *gorm.DB) (*gorm.DB, error, func()) {
	if logDB == nil {
		return nil, fmt.Errorf("日志库不可用"), nil
	}
	if !core.Migrator().HasTable(&models.HistoryMigration{}) {
		return logDB, nil, nil
	}
	var migration models.HistoryMigration
	err := core.First(&migration, models.HistoryMigrationSingletonID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return logDB, nil, nil
	}
	if err != nil {
		return nil, err, nil
	}
	if migration.SourceKind != string(LegacyLayoutMonolith) || migration.CompletedAtUnix != 0 || migration.State == "source_deleted" {
		return logDB, nil, nil
	}
	var row struct{ ChannelID uint }
	err = logDB.WithContext(ctx).Model(&models.ChannelDailyBilling{}).Select("channel_id").Take(&row).Error
	if err == nil {
		return logDB, nil, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err, nil
	}
	legacyDB, err := NewConnector().OpenLegacyReadOnly(LegacyLayoutInfo{Kind: LegacyLayoutMonolith, Path: migration.SourcePath})
	if err != nil {
		return nil, err, nil
	}
	sqlDB, err := legacyDB.DB()
	if err != nil {
		return nil, err, nil
	}
	return legacyDB, nil, func() { _ = sqlDB.Close() }
}
