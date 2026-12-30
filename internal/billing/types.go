package billing

import "time"

type Metric string

const (
	MetricRawCost    Metric = "raw_cost"
	MetricBilledCost Metric = "billed_cost"
	MetricTokens     Metric = "tokens"
	MetricCalls      Metric = "calls"
)

type PeriodKind string

const (
	PeriodLifetime PeriodKind = "lifetime"
	PeriodInterval PeriodKind = "interval"
	PeriodDaily    PeriodKind = "daily"
	PeriodWeekly   PeriodKind = "weekly"
	PeriodMonthly  PeriodKind = "monthly"
)

type OwnerType string

const (
	OwnerFundingSource OwnerType = "funding_source"
	OwnerUser          OwnerType = "user"
	OwnerGroup         OwnerType = "group"
	OwnerToken         OwnerType = "token"
	OwnerChannel       OwnerType = "channel"
)

type RequestKind string

const (
	RequestModel RequestKind = "model"
	RequestAPI   RequestKind = "api"
)

type Period struct {
	Kind     PeriodKind
	Anchor   time.Time
	Duration time.Duration
}

type QuotaSpec struct {
	Metric Metric `json:"metric"`
	Limit  int64  `json:"limit"`
	Period Period `json:"period"`
}

type Quota struct {
	ID        uint
	OwnerType OwnerType
	OwnerID   uint
	StartsAt  time.Time
	ExpiresAt time.Time
	QuotaSpec
}

type QuotaUsage struct {
	QuotaID     uint
	PeriodStart int64
	Metric      Metric
	Used        int64
}

type QuotaOwner struct {
	OwnerType OwnerType
	OwnerID   uint
}

type QuotaUsageKey struct {
	QuotaID     uint
	PeriodStart int64
}

type Plan struct {
	ID           uint
	Name         string
	Description  string
	Price        int64
	DurationDays int
	Priority     int
	Quotas       []QuotaSpec
	Purchasable  bool
}

type FundingSource struct {
	ID          uint
	UserID      uint
	PlanID      uint `json:"-"` // 模板编号仅供 Master 记录扣款来源。
	Name        string
	GrantMethod string
	IsWallet    bool
	Priority    int
	StartsAt    time.Time
	ExpiresAt   time.Time
	Quotas      []Quota
}

type BudgetRules struct {
	FundingSources  []FundingSource
	Limits          []Quota
	MinQuotaReserve int64
	FundingUnknown  bool
}

type Request struct {
	Kind      RequestKind
	StartedAt time.Time
	UserID    uint
	GroupID   uint
	TokenID   uint
	ChannelID uint
	Pricing   Pricing
}

// QuotaOwners 返回请求涉及的管理对象，公共渠道排在身份对象之后。
func (r Request) QuotaOwners() []QuotaOwner {
	// 1. 去掉没有 ID 的对象。
	var owners []QuotaOwner
	for _, owner := range [...]QuotaOwner{{OwnerUser, r.UserID}, {OwnerGroup, r.GroupID}, {OwnerToken, r.TokenID}, {OwnerChannel, r.ChannelID}} {
		if owner.OwnerID != 0 {
			owners = append(owners, owner)
		}
	}
	return owners
}

type Usage struct {
	Dispatched       bool
	SkipCallCount    bool
	PromptTokens     int64
	CompletionTokens int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

type Pricing struct {
	InputPrice          float64
	OutputPrice         float64
	CacheReadPrice      float64
	CacheWritePrice     float64
	PriceRatio          float64
	Free                bool
	BYOK                bool
	BYOKMode            string
	BYOKServiceFeeRatio float64
	PricePerCall        int64
	ConsumesQuota       bool
}

type Costs struct {
	RawInputCost      int64
	RawOutputCost     int64
	RawCacheReadCost  int64
	RawCacheWriteCost int64
	InputCost         int64
	OutputCost        int64
	CacheReadCost     int64
	CacheWriteCost    int64
	RawTotal          int64
	TotalCost         int64
	BillingFactor     float64
	PriceRatio        float64
}

type Decision struct {
	Allowed bool
	Reason  string
}

type Settlement struct {
	FundingSourceID uint
	Costs           Costs
	Deltas          []QuotaUsage
}
