package genericapi

import (
	"context"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/settings"
)

type SettingsFinder interface {
	Settings() settings.AgentSettings
}

type QuotaGate struct {
	budgets  app.BudgetReader
	settings SettingsFinder
}

func NewQuotaGate(budgets app.BudgetReader, settings SettingsFinder) *QuotaGate {
	return &QuotaGate{budgets: budgets, settings: settings}
}

// Allow 检查已授权通用 API 请求的资金来源和管理额度。
func (g *QuotaGate) Allow(ctx context.Context, request billing.Request) error {
	// 1. 只批查用户、组和令牌；API 上游不是公共模型渠道。
	if g == nil || g.budgets == nil || g.settings == nil {
		return nil
	}
	request.ChannelID = 0
	owners := request.QuotaOwners()
	if len(owners) == 0 {
		return nil
	}
	data := g.budgets.GetBudget(ctx, owners, request.StartedAt)
	rules, _ := data.RulesFor(owners, g.settings.Settings().MinQuotaReserve)
	if !billing.Check(request, rules, data.Usages).Allowed {
		return ErrInsufficientQuota
	}
	return nil
}
