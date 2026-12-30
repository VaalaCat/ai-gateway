package models

import "github.com/VaalaCat/ai-gateway/internal/billing"

// Quota 保存单条额度规则及其生效区间。
type Quota struct {
	ID                    uint               `gorm:"primaryKey" json:"id"`
	OwnerType             billing.OwnerType  `gorm:"not null;index:idx_quota_owner,priority:1" json:"owner_type"`
	OwnerID               uint               `gorm:"not null;index:idx_quota_owner,priority:2" json:"owner_id"`
	Metric                billing.Metric     `gorm:"not null" json:"metric"`
	Limit                 int64              `gorm:"not null" json:"limit"`
	PeriodKind            billing.PeriodKind `gorm:"not null" json:"period_kind"`
	PeriodAnchor          int64              `json:"period_anchor"`
	PeriodTimezone        string             `json:"period_timezone"`
	PeriodDurationSeconds int64              `json:"period_duration_seconds"`
	StartsAt              int64              `gorm:"not null;default:0;autoCreateTime:false" json:"starts_at"`
	ExpiresAt             int64              `gorm:"not null;default:0" json:"expires_at"`
	Ended                 bool               `gorm:"not null;default:false" json:"ended"`
}

// TableName 返回额度规则的核心库表名。
func (Quota) TableName() string {
	// 1. 使用约定的 quotas 表名。
	return "quotas"
}

// QuotaUsage 保存一条额度在一个周期内的累计值。
type QuotaUsage struct {
	QuotaID     uint           `gorm:"primaryKey;autoIncrement:false" json:"quota_id"`
	PeriodStart int64          `gorm:"primaryKey;autoIncrement:false" json:"period_start"`
	Metric      billing.Metric `gorm:"not null" json:"metric"`
	Used        int64          `gorm:"not null" json:"used"`
}
