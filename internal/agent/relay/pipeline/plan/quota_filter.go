package plan

import (
	"slices"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
)

type quotaFilter struct{}

func (quotaFilter) Name() string { return "quota" }

func (quotaFilter) Apply(fctx *FilterContext, in []ScoredCandidate) ([]ScoredCandidate, DropCode) {
	// 1. 读取同一模型的价格，用请求级额度逐个检查候选。
	store := fctx.candidateStore()
	if store == nil {
		if fctx.RequireQuotaFacts {
			return nil, DropFactsUnavailable
		}
		return in, DropNone
	}
	mc := store.GetModelConfig(fctx.RealModel)
	if mc == nil && fctx.RequireQuotaFacts && fctx.viewerInfo() != nil && fctx.viewerInfo().UserID != 0 {
		return nil, DropFactsUnavailable
	}
	settings := store.Settings()
	request := modelBudgetRequest(fctx.viewerInfo(), fctx.StartedAt)
	kept := make([]ScoredCandidate, 0, len(in))
	blocked := false
	for _, candidate := range in {
		request.ChannelID = candidatePublicChannelID(candidate)
		request.Pricing = candidatePricing(candidate, settings.BYOKBillingMode, mc)
		rules, unknown := fctx.Budget.RulesFor(request.QuotaOwners(), settings.MinQuotaReserve)
		if unknown && fctx.RequireQuotaFacts {
			return nil, DropFactsUnavailable
		}
		decision := billing.Check(request, rules, fctx.Budget.Usages)
		if decision.Allowed {
			kept = append(kept, candidate)
		} else if decision.Reason != "channel_limit" {
			blocked = true
		}
	}
	if len(kept) == 0 && blocked {
		return nil, DropInsufficientQuota
	}
	return kept, DropNone
}

func modelBudgetRequest(ui *app.UserInfo, at time.Time) billing.Request {
	r := billing.Request{Kind: billing.RequestModel, StartedAt: at}
	if ui != nil {
		r.UserID, r.GroupID, r.TokenID = ui.UserID, ui.GroupID, ui.TokenID
	}
	return r
}

func candidatePublicChannelID(candidate ScoredCandidate) uint {
	if candidate.Source == state.SourcePrivate {
		return 0
	}
	return candidate.SourceID
}

// excludeExpiredChannels 按本次请求入口时间剔除到期的公共渠道。
func excludeExpiredChannels(candidates []ScoredCandidate, at time.Time) []ScoredCandidate {
	// 1. 私有渠道不读取公共渠道截止字段。
	var kept []ScoredCandidate
	for i, candidate := range candidates {
		cutoff := candidate.Channel.DisableAt
		if candidate.Source != state.SourcePrivate && cutoff > 0 && at.Unix() >= cutoff {
			if kept == nil {
				kept = append(make([]ScoredCandidate, 0, len(candidates)-1), candidates[:i]...)
			}
			continue
		}
		if kept != nil {
			kept = append(kept, candidate)
		}
	}
	if kept != nil {
		return kept
	}
	return candidates
}

func appendCandidateBudgetOwners(owners []billing.QuotaOwner, candidates []ScoredCandidate, ui *app.UserInfo) []billing.QuotaOwner {
	if ui != nil && ui.UserID != 0 && ui.BYOKOnly {
		return owners
	}
	for _, candidate := range candidates {
		id := candidatePublicChannelID(candidate)
		owner := billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: id}
		if id != 0 && !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
	}
	return owners
}
