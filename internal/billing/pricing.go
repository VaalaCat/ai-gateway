package billing

const UnitsPerDollar int64 = 100_000

const BYOKServiceFee = "service_fee"

// price 计算原价与实付，保留旧计价的逐项截断。
func price(request Request, usage Usage) Costs {
	// 1. 通用 API 按单次价格计费，不生成 Token 价格分项。
	p := request.Pricing
	if request.Kind == RequestAPI {
		costs := Costs{RawTotal: p.PricePerCall, PriceRatio: 1}
		if !p.Free {
			costs.TotalCost = p.PricePerCall
			costs.BillingFactor = 1
		}
		return costs
	}

	// 2. 模型四个分项先换算为内部单位并分别截断。
	unitCost := func(tokens int64, rate float64) int64 {
		if tokens <= 0 || rate <= 0 {
			return 0
		}
		return int64(float64(tokens) * rate / 1_000_000 * float64(UnitsPerDollar))
	}
	costs := Costs{
		RawInputCost:      unitCost(usage.PromptTokens, p.InputPrice),
		RawOutputCost:     unitCost(usage.CompletionTokens, p.OutputPrice),
		RawCacheReadCost:  unitCost(usage.CacheReadTokens, p.CacheReadPrice),
		RawCacheWriteCost: unitCost(usage.CacheWriteTokens, p.CacheWritePrice),
		PriceRatio:        1,
	}
	costs.RawTotal = costs.RawInputCost + costs.RawOutputCost + costs.RawCacheReadCost + costs.RawCacheWriteCost

	// 3. 选择实际倍率，再逐项截断并相加。
	costs.BillingFactor = p.billingFactor()
	if !p.Free && !p.BYOK {
		costs.PriceRatio = costs.BillingFactor
	}
	costs.InputCost = int64(float64(costs.RawInputCost) * costs.BillingFactor)
	costs.OutputCost = int64(float64(costs.RawOutputCost) * costs.BillingFactor)
	costs.CacheReadCost = int64(float64(costs.RawCacheReadCost) * costs.BillingFactor)
	costs.CacheWriteCost = int64(float64(costs.RawCacheWriteCost) * costs.BillingFactor)
	costs.TotalCost = costs.InputCost + costs.OutputCost + costs.CacheReadCost + costs.CacheWriteCost
	return costs
}

func (p Pricing) billingFactor() float64 {
	switch {
	case p.Free:
		return 0
	case p.BYOK:
		if p.BYOKMode == BYOKServiceFee {
			return p.BYOKServiceFeeRatio
		}
		return 0
	case p.PriceRatio > 0:
		return p.PriceRatio
	default:
		return 1
	}
}

func (r Request) hasRawPrice() bool {
	p := r.Pricing
	if r.Kind == RequestAPI {
		return p.PricePerCall > 0
	}
	return p.InputPrice > 0 || p.OutputPrice > 0 || p.CacheReadPrice > 0 || p.CacheWritePrice > 0
}

func (r Request) requiresFunding() bool {
	if r.UserID == 0 || r.Pricing.Free || !r.hasRawPrice() {
		return false
	}
	return r.Kind == RequestAPI || r.Pricing.billingFactor() > 0
}
