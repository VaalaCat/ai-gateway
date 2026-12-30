package billing

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"time"
)

var (
	ErrNoFundingSource = errors.New("no applicable funding source")
	ErrFundingUnknown  = errors.New("funding sources unknown")
)

// Check 先检查管理限额，再判断是否需要且存在可用付款来源。
func Check(request Request, rules BudgetRules, balances []QuotaUsage) Decision {
	// 1. 免费调用仍检查原价、Token 和次数中会消耗的额度。
	used := indexQuotaUsage(balances)
	pricedRequest := request.Pricing.ConsumesQuota && !request.Pricing.Free
	consumesQuota := pricedRequest && request.UserID != 0
	for _, quota := range rules.Limits {
		if !quota.applies(request) {
			continue
		}
		if (quota.Metric == MetricRawCost && !request.hasRawPrice() && !pricedRequest) || (quota.Metric == MetricBilledCost && !pricedRequest) {
			continue
		}
		if used[quota.key(request.StartedAt)] >= quota.Limit {
			if quota.OwnerType == OwnerChannel {
				return Decision{Reason: "channel_limit"}
			}
			return Decision{Reason: "admin_limit"}
		}
	}

	// 2. 已知管理项通过后，只检查付费请求的来源。
	if !consumesQuota {
		return Decision{Allowed: true}
	}
	for _, source := range rules.FundingSources {
		if !source.applies(request) {
			continue
		}
		if source.hasCapacity(request, false, func(quota Quota) bool {
			threshold := int64(0)
			if source.IsWallet && quota.Metric == MetricBilledCost {
				threshold = rules.MinQuotaReserve
			}
			return remainingAbove(quota.Limit, used[quota.key(request.StartedAt)], threshold)
		}) {
			return Decision{Allowed: true}
		}
	}
	if rules.FundingUnknown {
		return Decision{Allowed: true, Reason: "unknown"}
	}
	return Decision{Reason: "insufficient_quota"}
}

// Settle 为已发出的请求计价，累计管理限额并选择唯一付款来源。
func Settle(request Request, usage Usage, rules BudgetRules, balances []QuotaUsage) (result Settlement, err error) {
	// 1. 未实际派发的请求不产生费用或增量。
	if !usage.Dispatched {
		return Settlement{}, nil
	}
	result.Costs = price(request, usage)
	defer func() {
		slices.SortFunc(result.Deltas, func(a, b QuotaUsage) int { return cmp.Compare(a.QuotaID, b.QuotaID) })
	}()
	seen := make(map[uint]bool)
	appendDeltas := func(quotas []Quota) {
		for _, quota := range quotas {
			if seen[quota.ID] || !quota.applies(request) {
				continue
			}
			amount := usageAmount(quota.Metric, usage, result.Costs)
			if amount != 0 {
				seen[quota.ID] = true
				result.Deltas = append(result.Deltas, QuotaUsage{QuotaID: quota.ID, Metric: quota.Metric, PeriodStart: quota.Period.StartAt(request.StartedAt), Used: amount})
			}
		}
	}
	appendDeltas(rules.Limits)
	if rules.FundingUnknown {
		return result, ErrFundingUnknown
	}
	if !request.requiresFunding() {
		return result, nil
	}

	// 2. 按优先级和 ID 选择能承担所有适用额度的来源。
	used := indexQuotaUsage(balances)
	sources := slices.Clone(rules.FundingSources)
	slices.SortFunc(sources, func(a, b FundingSource) int {
		if order := cmp.Compare(b.Priority, a.Priority); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var selected, wallet, lastSubscription *FundingSource
	for i := range sources {
		source := &sources[i]
		if !source.applies(request) {
			continue
		}
		if source.hasCapacity(request, usage.SkipCallCount, func(quota Quota) bool { return true }) {
			if source.IsWallet {
				wallet = source
			} else {
				lastSubscription = source
			}
		}
		if source.hasCapacity(request, usage.SkipCallCount, func(quota Quota) bool {
			amount := usageAmount(quota.Metric, usage, result.Costs)
			return remainingAtLeast(quota.Limit, used[quota.key(request.StartedAt)], amount)
		}) {
			selected = source
			break
		}
	}

	// 3. 不拆单；所有来源不足时由钱包或最后一个适用订阅承担。
	if selected == nil {
		selected = wallet
		if selected == nil {
			selected = lastSubscription
		}
	}
	if selected == nil {
		return result, ErrNoFundingSource
	}
	result.FundingSourceID = selected.ID
	appendDeltas(selected.Quotas)
	return result, nil
}

type quotaPeriodKey struct {
	id          uint
	periodStart int64
}

func (q Quota) key(at time.Time) quotaPeriodKey {
	return quotaPeriodKey{id: q.ID, periodStart: q.Period.StartAt(at)}
}

func indexQuotaUsage(balances []QuotaUsage) map[quotaPeriodKey]int64 {
	used := make(map[quotaPeriodKey]int64, len(balances))
	for _, balance := range balances {
		used[quotaPeriodKey{id: balance.QuotaID, periodStart: balance.PeriodStart}] = balance.Used
	}
	return used
}

func (q Quota) applies(request Request) bool {
	if !activeAt(request.StartedAt, q.StartsAt, q.ExpiresAt) {
		return false
	}
	switch q.Metric {
	case MetricRawCost, MetricBilledCost, MetricCalls:
		return request.Kind == RequestModel || request.Kind == RequestAPI
	case MetricTokens:
		return request.Kind == RequestModel
	default:
		return false
	}
}

func activeAt(at, startsAt, expiresAt time.Time) bool {
	return (startsAt.IsZero() || at.Unix() >= startsAt.Unix()) && (expiresAt.IsZero() || at.Unix() < expiresAt.Unix())
}

func (s FundingSource) applies(request Request) bool {
	return (s.UserID == 0 || s.UserID == request.UserID) && activeAt(request.StartedAt, s.StartsAt, s.ExpiresAt)
}

func (s FundingSource) hasCapacity(request Request, skipCallCount bool, fits func(Quota) bool) bool {
	any := false
	for _, quota := range s.Quotas {
		if quota.applies(request) && !(skipCallCount && quota.Metric == MetricCalls) {
			any = true
			if !fits(quota) {
				return false
			}
		}
	}
	return any
}

func usageAmount(metric Metric, usage Usage, costs Costs) int64 {
	switch metric {
	case MetricRawCost:
		return costs.RawTotal
	case MetricBilledCost:
		return costs.TotalCost
	case MetricTokens:
		return usage.PromptTokens + usage.CompletionTokens
	case MetricCalls:
		if usage.SkipCallCount {
			return 0
		}
		return 1
	default:
		return 0
	}
}

func remainingAbove(limit, used, reserve int64) bool {
	return reserve < math.MaxInt64 && remainingAtLeast(limit, used, reserve+1)
}

func remainingAtLeast(limit, used, amount int64) bool {
	if amount > 0 && used > math.MaxInt64-amount {
		return false
	}
	if amount < 0 && used < math.MinInt64-amount {
		return true
	}
	return used+amount <= limit
}
