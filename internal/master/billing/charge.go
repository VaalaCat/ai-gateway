package billing

import (
	"context"
	"errors"
	"fmt"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ChargeInput 保存同一逻辑请求的计费资料和模型日志。
type ChargeInput struct {
	RequestID      string
	Request        corebilling.Request
	Usage          corebilling.Usage
	Log            *models.UsageLog
	writeLegacyLog func(dao.Context, *models.UsageLog) error
}

// ChargeResult 保存已提交的结算、扣款来源和相关周期累计值。
type ChargeResult struct {
	Inserted          bool
	Settlement        corebilling.Settlement
	FundingSourceName string
	PlanID            uint
	Usages            []corebilling.QuotaUsage
	UserMissing       bool
}

// CommitCharge 在核心库内按请求号提交一次计费。
func CommitCharge(ctx dao.Context, input ChargeInput) (ChargeResult, error) {
	if input.RequestID == "" || (input.Request.Kind != corebilling.RequestModel && input.Request.Kind != corebilling.RequestAPI) ||
		(input.Request.Kind == corebilling.RequestModel && (input.Log == nil || input.Log.RequestID != input.RequestID)) {
		return ChargeResult{}, fmt.Errorf("invalid charge request")
	}
	var result ChargeResult
	err := dao.RunInCoreTx(ctx, func(txCtx dao.Context) error {
		// 1. 先取得写事务，再查同一逻辑请求是否已经结算。
		query, mutation := dao.NewAdminQuery(txCtx), dao.NewAdminMutation(txCtx).Billing()
		db := txCtx.GetCoreDB()
		request := input.Request
		exists, err := mutation.LockBillingUser(request.UserID)
		if err != nil {
			return err
		}
		if request.Kind == corebilling.RequestAPI {
			var apiBillingLog models.APIBillingLog
			err = db.Where("request_id = ?", input.RequestID).Take(&apiBillingLog).Error
			if err == nil {
				result.Settlement.Costs.TotalCost = apiBillingLog.TotalCost
				result.Settlement.FundingSourceID = apiBillingLog.FundingSourceID
				return nil
			}
		} else {
			err = db.Select("id").Where("request_id = ?", input.RequestID).Take(&models.BillingLog{}).Error
			if errors.Is(err, gorm.ErrRecordNotFound) && input.writeLegacyLog != nil {
				err = db.Select("id").Where("request_id = ?", input.RequestID).Take(&models.UsageLog{}).Error
			}
			if err == nil {
				return nil
			}
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// 2. 按请求起点取适用额度和用量。已删除用户不再选择付款来源。
		var rules corebilling.BudgetRules
		var balances []corebilling.QuotaUsage
		result.UserMissing = request.UserID != 0 && !exists
		if result.UserMissing {
			request.UserID, request.GroupID, request.TokenID = 0, 0, 0
		}
		if input.Usage.Dispatched {
			if exists && request.GroupID == 0 {
				user, err := query.User().GetByID(request.UserID)
				if err != nil {
					return err
				}
				request.GroupID = user.GroupID
				if request.GroupID == 0 {
					request.GroupID = 1
				}
			}
			var owners []corebilling.QuotaOwner
			for _, owner := range []corebilling.QuotaOwner{
				{OwnerType: corebilling.OwnerUser, OwnerID: request.UserID}, {OwnerType: corebilling.OwnerGroup, OwnerID: request.GroupID},
				{OwnerType: corebilling.OwnerToken, OwnerID: request.TokenID}, {OwnerType: corebilling.OwnerChannel, OwnerID: request.ChannelID},
			} {
				if owner.OwnerID != 0 {
					owners = append(owners, owner)
				}
			}
			rules.Limits, err = query.Billing().ListQuotas(owners, request.StartedAt)
			if err != nil {
				return err
			}
			if exists {
				rules.FundingSources, err = query.Billing().ListFundingSources(request.UserID, request.StartedAt)
				if err != nil {
					return err
				}
				balances, err = query.Billing().LoadQuotaUsages(fundingUsageKeys(rules.FundingSources, request))
				if err != nil {
					return err
				}
			}
		}
		result.Settlement, err = corebilling.Settle(request, input.Usage, rules, balances)
		if errors.Is(err, corebilling.ErrNoFundingSource) && exists {
			// 3. 没有适用资金来源时补建零余额钱包。
			if _, err = mutation.EnsureWallet(request.UserID, 0, 0); err != nil {
				return err
			}
			rules.FundingSources, err = query.Billing().ListFundingSources(request.UserID, request.StartedAt)
			if err != nil {
				return err
			}
			balances, err = query.Billing().LoadQuotaUsages(fundingUsageKeys(rules.FundingSources, request))
			if err != nil {
				return err
			}
			result.Settlement, err = corebilling.Settle(request, input.Usage, rules, balances)
		}
		if err != nil {
			return err
		}

		// 4. 插入模型或通用 API 账单，累计用量并读回本次修改的行。
		conflict := clause.OnConflict{Columns: []clause.Column{{Name: "request_id"}}, DoNothing: true}
		var inserted *gorm.DB
		if request.Kind == corebilling.RequestAPI {
			inserted = db.Clauses(conflict).Create(&models.APIBillingLog{RequestID: input.RequestID, UserID: input.Request.UserID,
				FundingSourceID: result.Settlement.FundingSourceID, TotalCost: result.Settlement.Costs.TotalCost, StartedAt: request.StartedAt.Unix()})
		} else {
			applyChargeCosts(input.Log, result.Settlement.Costs)
			fact := billingLogFromUsage(input.Log)
			fact.StartedAt, fact.FundingSourceID = request.StartedAt.Unix(), result.Settlement.FundingSourceID
			inserted = db.Clauses(conflict).Create(&fact)
			input.Log.CreatedAt = fact.CreatedAt
		}
		if inserted.Error != nil || inserted.RowsAffected == 0 {
			return inserted.Error
		}
		if err := mutation.ApplyQuotaDeltas(result.Settlement.Deltas); err != nil {
			return err
		}
		keys := make([]corebilling.QuotaUsageKey, 0, len(result.Settlement.Deltas))
		for _, delta := range result.Settlement.Deltas {
			keys = append(keys, corebilling.QuotaUsageKey{QuotaID: delta.QuotaID, PeriodStart: delta.PeriodStart})
		}
		result.Usages, err = query.Billing().LoadQuotaUsages(keys)
		if err != nil {
			return err
		}
		if input.writeLegacyLog != nil {
			if err := input.writeLegacyLog(txCtx, input.Log); err != nil {
				return err
			}
		}
		// 5. 从本次已加载的来源中记录最终扣款的名称和模板编号。
		if id := result.Settlement.FundingSourceID; id != 0 {
			for _, source := range rules.FundingSources {
				if source.ID == id {
					result.FundingSourceName, result.PlanID = source.Name, source.PlanID
					break
				}
			}
		}
		result.Inserted = true
		return nil
	})
	if err != nil {
		return ChargeResult{}, err
	}
	return result, nil
}

func fundingUsageKeys(sources []corebilling.FundingSource, request corebilling.Request) []corebilling.QuotaUsageKey {
	var keys []corebilling.QuotaUsageKey
	for _, source := range sources {
		for _, quota := range source.Quotas {
			keys = append(keys, corebilling.QuotaUsageKey{QuotaID: quota.ID, PeriodStart: quota.Period.StartAt(request.StartedAt)})
		}
	}
	return keys
}

func applyChargeCosts(log *models.UsageLog, costs corebilling.Costs) {
	log.InputCost, log.OutputCost = costs.InputCost, costs.OutputCost
	log.CacheReadCost, log.CacheWriteCost, log.TotalCost = costs.CacheReadCost, costs.CacheWriteCost, costs.TotalCost
	log.RawInputCost, log.RawOutputCost = &costs.RawInputCost, &costs.RawOutputCost
	log.RawCacheReadCost, log.RawCacheWriteCost = &costs.RawCacheReadCost, &costs.RawCacheWriteCost
	log.BillingFactor = &costs.BillingFactor
	log.PriceRatio = costs.PriceRatio
	if log.PriceRatio == 0 {
		log.PriceRatio = 1
	}
}

// PublishChargeUsages 发回本次核心事务提交的周期累计值。
func PublishChargeUsages(ctx context.Context, bus app.EventBus, source string, result ChargeResult) error {
	// 1. 只向来源 Agent 发送非空的已提交用量。
	if bus == nil || source == "" || !result.Inserted || len(result.Usages) == 0 {
		return nil
	}
	return events.PublishQuotaUsagesSync(ctx, bus, protocol.QuotaUsagesSync{AgentID: source, Usages: result.Usages})
}
