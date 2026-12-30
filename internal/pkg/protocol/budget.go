package protocol

import (
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"slices"
)

// BudgetData 是一次额度读取的结果；没有规则的已读取对象也在 Owners 中。
type BudgetData struct {
	Owners      []billing.QuotaOwner    `json:"owners,omitempty"`
	Sources     []billing.FundingSource `json:"sources,omitempty"`
	Limits      []billing.Quota         `json:"limits,omitempty"`
	Usages      []billing.QuotaUsage    `json:"usages,omitempty"`
	Unavailable []billing.QuotaOwner    `json:"unavailable,omitempty"`
}

// RulesFor 提取一次候选检查使用的管理额度和资金来源。
func (b BudgetData) RulesFor(owners []billing.QuotaOwner, reserve int64) (billing.BudgetRules, bool) {
	// 1. 区分已确认空集与未读到的对象。
	rules := billing.BudgetRules{MinQuotaReserve: reserve}
	unknown := false
	for _, owner := range owners {
		if !slices.Contains(b.Owners, owner) || slices.Contains(b.Unavailable, owner) {
			unknown = true
			rules.FundingUnknown = rules.FundingUnknown || owner.OwnerType == billing.OwnerUser
			continue
		}
		for _, limit := range b.Limits {
			if limit.OwnerType == owner.OwnerType && limit.OwnerID == owner.OwnerID {
				rules.Limits = append(rules.Limits, limit)
			}
		}
		if owner.OwnerType == billing.OwnerUser {
			for _, source := range b.Sources {
				if source.UserID == owner.OwnerID {
					rules.FundingSources = append(rules.FundingSources, source)
				}
			}
		}
	}
	return rules, unknown
}

// FetchBudgetRequest 列出本次需要补查的用户、组、Token 或公共渠道。
type FetchBudgetRequest struct {
	Owners []billing.QuotaOwner `json:"owners"`
}

const FetchBudgetMaxOwners = FullSyncMaxPageSize

// QuotaUsagesSync 在结算提交后将累计值发回一个来源 Agent。
type QuotaUsagesSync struct {
	AgentID string               `json:"agent_id"`
	Usages  []billing.QuotaUsage `json:"usages"`
}

// BudgetChanged 在计费配置修改后通知 Agent 按对象重新取数。
type BudgetChanged struct {
	Owners []billing.QuotaOwner `json:"owners"`
}
