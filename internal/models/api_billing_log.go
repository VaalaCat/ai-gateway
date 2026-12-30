package models

// APIBillingLog 记录核心库内一笔通用 API 的结算。
type APIBillingLog struct {
	RequestID       string `gorm:"primaryKey;size:64"`
	UserID          uint
	FundingSourceID uint
	TotalCost       int64
	StartedAt       int64
	CreatedAt       int64 `gorm:"autoCreateTime;index"`
}
