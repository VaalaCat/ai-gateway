package database

import (
	"context"
	"fmt"
	"math"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type billingWalletMigration struct {
	UserID uint `gorm:"primaryKey;autoIncrement:false"`
}

// legacyWalletBalance 只供旧库拆分和钱包导入读取余额列。
type legacyWalletBalance struct {
	ID        uint
	Quota     int64 `gorm:"default:0"`
	UsedQuota int64 `gorm:"default:0"`
}

func (legacyWalletBalance) TableName() string { return "users" }

// MigrateBilling 导入旧钱包和公共渠道配置。
func MigrateBilling(ctx context.Context, core, logDB *gorm.DB, logger *zap.Logger) error {
	if err := migrateWallets(ctx, core, logger); err != nil {
		return err
	}
	return migrateChannelQuotas(ctx, core, logDB, logger)
}

func migrateWallets(ctx context.Context, core *gorm.DB, logger *zap.Logger) error {
	// 1. 探测旧列并创建本次迁移专用的进度表。
	db := core.WithContext(ctx)
	if err := db.AutoMigrate(&billingWalletMigration{}); err != nil {
		return err
	}
	if !db.Migrator().HasColumn("users", "quota") || !db.Migrator().HasColumn("users", "used_quota") {
		return nil
	}
	var last uint
	for {
		var rows []legacyWalletBalance
		if err := db.Table("users AS u").Select("u.id, COALESCE(u.quota, 0) AS quota, COALESCE(u.used_quota, 0) AS used_quota").
			Where("u.id > ? AND NOT EXISTS (SELECT 1 FROM funding_sources f WHERE f.user_id = u.id AND f.is_wallet = 1) AND NOT EXISTS (SELECT 1 FROM billing_wallet_migrations m WHERE m.user_id = u.id)", last).
			Order("u.id").Limit(200).Scan(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		// 2. 每个用户独立提交钱包、初始用量和进度。
		for _, row := range rows {
			last = row.ID
			overflow := (row.UsedQuota > 0 && row.Quota > math.MaxInt64-row.UsedQuota) || (row.UsedQuota < 0 && row.Quota < math.MinInt64-row.UsedQuota)
			if err := db.Transaction(func(tx *gorm.DB) error {
				if overflow {
					return tx.Create(&billingWalletMigration{UserID: row.ID}).Error
				}
				wallet := models.FundingSource{UserID: row.ID, Name: "钱包", IsWallet: true}
				if err := tx.Create(&wallet).Error; err != nil {
					return err
				}
				quota := models.Quota{OwnerType: billing.OwnerFundingSource, OwnerID: wallet.ID, Metric: billing.MetricBilledCost, Limit: row.Quota + row.UsedQuota, PeriodKind: billing.PeriodLifetime}
				if err := tx.Create(&quota).Error; err != nil {
					return err
				}
				if row.UsedQuota != 0 {
					if err := tx.Create(&models.QuotaUsage{QuotaID: quota.ID, Metric: quota.Metric, Used: row.UsedQuota}).Error; err != nil {
						return err
					}
				}
				return tx.Create(&billingWalletMigration{UserID: row.ID}).Error
			}); err != nil {
				return fmt.Errorf("migrate wallet for user %d: %w", row.ID, err)
			}
			if overflow && logger != nil {
				logger.Warn("旧钱包额度溢出，跳过该用户", zap.Uint("user_id", row.ID))
			}
		}
	}
}
