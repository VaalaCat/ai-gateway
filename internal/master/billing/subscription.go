package billing

import (
	"errors"
	"math"
	"strings"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"gorm.io/gorm"
)

var (
	ErrInsufficientQuota = errors.New("insufficient quota")
	ErrPlanUnavailable   = errors.New("plan is unavailable")
	ErrPlanPriceChanged  = errors.New("plan price changed")
	ErrInvalidQuota      = errors.New("invalid quota")
)

// OpenSubscriptionInput 保存服务端确认的开通对象与价格。
type OpenSubscriptionInput struct {
	UserID, PlanID uint
	OperationID    string
	ExpectedPrice  int64
	Grant          bool
	StartsAt       time.Time
}

// OpenSubscription 用钱包购买一份套餐，或由管理员发放。
func OpenSubscription(ctx dao.Context, input OpenSubscriptionInput) (corebilling.FundingSource, error) {
	// 1. 校验开通编号和内部身份。
	input.OperationID = strings.TrimSpace(input.OperationID)
	if input.UserID == 0 || input.PlanID == 0 || input.OperationID == "" || len(input.OperationID) > 128 || input.ExpectedPrice < 0 || input.StartsAt.IsZero() {
		return corebilling.FundingSource{}, ErrInvalidQuota
	}
	method := "purchase"
	if input.Grant {
		method = "grant"
	}
	var out corebilling.FundingSource
	err := dao.RunInCoreTx(ctx, func(tx dao.Context) error {
		// 2. 使用与结算相同的写锁，先检查重复开通。
		m, q := dao.NewAdminMutation(tx).Billing(), dao.NewAdminQuery(tx).Billing()
		found, err := m.LockBillingUser(input.UserID)
		if err != nil {
			return err
		}
		if !found {
			return gorm.ErrRecordNotFound
		}
		source, err := q.FindFundingOperation(input.UserID, input.OperationID)
		if err == nil {
			if source.PlanID != input.PlanID || source.GrantMethod != method {
				return ErrPlanUnavailable
			}
			out, err = subscriptionDetails(q, source)
			return err
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		// 3. 读取当前模板，核对购买条件并扣钱包永久用量。
		plan, err := q.GetPlan(input.PlanID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrPlanUnavailable
		}
		if err != nil {
			return err
		}
		if plan.DurationDays <= 0 || plan.DurationDays > 36500 || len(plan.Quotas) == 0 || plan.Price < 0 || (!input.Grant && !plan.Purchasable) {
			return ErrPlanUnavailable
		}
		var paid int64
		if !input.Grant {
			if plan.Price != input.ExpectedPrice {
				return ErrPlanPriceChanged
			}
			paid = plan.Price
			wallets, err := q.WalletBalances([]uint{input.UserID})
			if err != nil {
				return err
			}
			balance := wallets[input.UserID]
			if balance.Remaining < paid {
				return ErrInsufficientQuota
			}
			if paid > 0 {
				if balance.Used > math.MaxInt64-paid {
					return ErrInvalidQuota
				}
				sources, err := q.ListFundingSources(input.UserID, input.StartsAt)
				if err != nil {
					return err
				}
				var walletQuota uint
				for _, source := range sources {
					if !source.IsWallet {
						continue
					}
					for _, quota := range source.Quotas {
						if quota.Metric == corebilling.MetricBilledCost && quota.Period.Kind == corebilling.PeriodLifetime {
							walletQuota = quota.ID
							break
						}
					}
				}
				if walletQuota == 0 {
					return ErrInsufficientQuota
				}
				if err := m.ApplyQuotaDeltas([]corebilling.QuotaUsage{{QuotaID: walletQuota, Metric: corebilling.MetricBilledCost, Used: paid}}); err != nil {
					return err
				}
			}
		}
		// 4. 复制规则到独立的资金来源。
		source = &models.FundingSource{UserID: input.UserID, PlanID: plan.ID, Name: plan.Name, Priority: plan.Priority,
			PaidAmount: paid, GrantMethod: method, OperationID: input.OperationID, StartsAt: input.StartsAt.Unix(), ExpiresAt: input.StartsAt.AddDate(0, 0, plan.DurationDays).Unix()}
		if err := m.CreateFundingSource(source, plan.Quotas); err != nil {
			return err
		}
		out, err = subscriptionDetails(q, source)
		return err
	})
	if err != nil {
		return corebilling.FundingSource{}, err
	}
	return out, nil
}

func subscriptionDetails(q dao.AdminBillingQuery, source *models.FundingSource) (corebilling.FundingSource, error) {
	start := time.Unix(source.StartsAt, 0)
	quotas, err := q.ListQuotas([]corebilling.QuotaOwner{{OwnerType: corebilling.OwnerFundingSource, OwnerID: source.ID}}, start)
	return corebilling.FundingSource{ID: source.ID, UserID: source.UserID, Name: source.Name, Priority: source.Priority,
		StartsAt: start, ExpiresAt: time.Unix(source.ExpiresAt, 0), Quotas: quotas}, err
}
