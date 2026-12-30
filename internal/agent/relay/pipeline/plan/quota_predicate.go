package plan

import (
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/models"
)

// candidatePricing 读取候选的价格，包括免费请求适用的模型原价。
func candidatePricing(candidate ScoredCandidate, byokMode string, mc *models.ModelConfig) billing.Pricing {
	// 1. 只在候选实际计费时检查资金来源。
	p := billing.Pricing{ConsumesQuota: ChannelConsumesQuota(candidate.Channel, candidate.Source, byokMode, mc), Free: candidate.Channel.Free,
		BYOK: candidate.Source == state.SourcePrivate, BYOKMode: byokMode}
	if mc != nil {
		p.InputPrice, p.OutputPrice, p.CacheReadPrice, p.CacheWritePrice = mc.InputPrice, mc.OutputPrice, mc.CacheReadPrice, mc.CacheWritePrice
	}
	return p
}

// ChannelConsumesQuota 返回该候选这次请求是否会从用户额度扣费。
// 与 settler 零成本判定同源:Channel.Free / BYOK 免费模式 / 模型未定价 → 不扣。
func ChannelConsumesQuota(ch *models.Channel, source state.ChannelSource, byokBillingMode string, mc *models.ModelConfig) bool {
	if ch.Free {
		return false
	}
	if source == state.SourcePrivate && byokBillingMode != consts.BYOKBillingModeServiceFee {
		return false
	}
	return modelIsPriced(mc)
}

func modelIsPriced(mc *models.ModelConfig) bool {
	return mc != nil && (mc.InputPrice > 0 || mc.OutputPrice > 0 || mc.CacheReadPrice > 0 || mc.CacheWritePrice > 0)
}
