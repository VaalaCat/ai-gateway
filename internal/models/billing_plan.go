package models

import (
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"gorm.io/datatypes"
)

// Plan 是可复制到资金来源的套餐模板。
type Plan struct {
	ID           uint                                   `gorm:"primaryKey" json:"id"`
	Name         string                                 `json:"name"`
	Description  string                                 `json:"description"`
	Price        int64                                  `json:"price"`
	DurationDays int                                    `json:"duration_days"`
	Priority     int                                    `json:"priority"`
	Quotas       datatypes.JSONSlice[billing.QuotaSpec] `json:"quotas"`
	Purchasable  bool                                   `json:"purchasable"`
}

// FundingSource 保存钱包或一次套餐开通的资料。
type FundingSource struct {
	ID          uint   `gorm:"primaryKey" json:"id"`
	UserID      uint   `gorm:"not null;index;uniqueIndex:idx_funding_wallet,where:is_wallet = 1;uniqueIndex:idx_funding_operation,priority:1,where:operation_id <> ''" json:"user_id"`
	PlanID      uint   `json:"plan_id"`
	Name        string `json:"name"`
	IsWallet    bool   `gorm:"not null;default:false" json:"is_wallet"`
	Priority    int    `json:"priority"`
	PaidAmount  int64  `json:"paid_amount"`
	GrantMethod string `json:"grant_method"`
	OperationID string `gorm:"not null;default:'';uniqueIndex:idx_funding_operation,priority:2,where:operation_id <> ''" json:"operation_id"`
	StartsAt    int64  `gorm:"not null;default:0;autoCreateTime:false" json:"starts_at"`
	ExpiresAt   int64  `gorm:"not null;default:0" json:"expires_at"`
}
