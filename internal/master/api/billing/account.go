package billing

import (
	"time"

	core "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/master/api/middleware"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
)

type AccountQuota struct {
	ID          uint        `json:"id"`
	Metric      core.Metric `json:"metric"`
	Limit       int64       `json:"limit"`
	Used        int64       `json:"used"`
	PeriodStart int64       `json:"period_start"`
	ResetAt     int64       `json:"reset_at"`
	Period      core.Period `json:"period"`
}

type AccountSubscription struct {
	ID          uint           `json:"id"`
	Name        string         `json:"name"`
	StartsAt    int64          `json:"starts_at"`
	ExpiresAt   int64          `json:"expires_at"`
	GrantMethod string         `json:"grant_method"`
	Quotas      []AccountQuota `json:"quotas"`
}

type AccountResponse struct {
	Quota                 int64                  `json:"quota"`
	UsedQuota             int64                  `json:"used_quota"`
	WalletFundingSourceID uint                   `json:"wallet_funding_source_id"`
	Subscriptions         []AccountSubscription  `json:"subscriptions"`
	History               []models.FundingSource `json:"history"`
	HistoryTotal          int64                  `json:"history_total"`
}

// Account 返回登录用户的钱包、当前套餐和开通记录。
func (h *Handler) Account(c *app.Context, req api.PaginationQuery) (AccountResponse, error) {
	if c.UserInfo == nil || c.UserInfo.UserID == 0 {
		return AccountResponse{}, api.UnauthorizedError("unauthorized")
	}
	// 1. 只读取登录用户的资金来源和钱包余额。
	id, at := c.UserInfo.UserID, time.Now()
	q := billingQuery(c)
	wallets, err := q.WalletBalances([]uint{id})
	if err != nil {
		return AccountResponse{}, billingHTTPError(err)
	}
	sources, err := q.ListFundingSources(id, at)
	if err != nil {
		return AccountResponse{}, billingHTTPError(err)
	}
	page, size := api.NormalizePagination(req.Page, req.PageSize)
	history, total, err := q.ListFundingRecords(dao.ListOptions{Page: page, PageSize: size}, nil, id)
	if err != nil {
		return AccountResponse{}, billingHTTPError(err)
	}
	// 2. 一次补齐各份套餐的当前周期累计值。
	resp := AccountResponse{Quota: wallets[id].Remaining, UsedQuota: wallets[id].Used, Subscriptions: []AccountSubscription{}, History: history, HistoryTotal: total}
	if resp.History == nil {
		resp.History = []models.FundingSource{}
	}
	var keys []core.QuotaUsageKey
	for _, source := range sources {
		if source.IsWallet {
			resp.WalletFundingSourceID = source.ID
			continue
		}
		sub := AccountSubscription{ID: source.ID, Name: source.Name, StartsAt: accountUnix(source.StartsAt), ExpiresAt: accountUnix(source.ExpiresAt), GrantMethod: source.GrantMethod, Quotas: []AccountQuota{}}
		for _, quota := range source.Quotas {
			start := quota.Period.StartAt(at)
			keys = append(keys, core.QuotaUsageKey{QuotaID: quota.ID, PeriodStart: start})
			sub.Quotas = append(sub.Quotas, AccountQuota{ID: quota.ID, Metric: quota.Metric, Limit: quota.Limit, PeriodStart: start, ResetAt: quota.Period.NextAt(at), Period: quota.Period})
		}
		resp.Subscriptions = append(resp.Subscriptions, sub)
	}
	rows, err := q.LoadQuotaUsages(keys)
	if err != nil {
		return AccountResponse{}, billingHTTPError(err)
	}
	used := make(map[uint]int64, len(rows))
	for _, row := range rows {
		used[row.QuotaID] = row.Used
	}
	for _, sub := range resp.Subscriptions {
		for i := range sub.Quotas {
			sub.Quotas[i].Used = used[sub.Quotas[i].ID]
		}
	}
	return resp, nil
}

type FundingSourceOptionsRequest struct {
	api.PaginationQuery
	UserID *uint `form:"user_id" binding:"omitempty,gt=0,lte=9223372036854775807"`
}

// FundingSourceOptions 返回日志筛选用的单用户扣款来源。
func (h *Handler) FundingSourceOptions(c *app.Context, req FundingSourceOptionsRequest) (api.PaginatedResponse[dao.FundingSourceOption], error) {
	// 1. 普通用户固定查本人，管理员必须明确指定一个用户。
	scope := middleware.GetScope(c.Context)
	if scope == nil || scope.UserID == 0 {
		return api.PaginatedResponse[dao.FundingSourceOption]{}, api.UnauthorizedError("unauthorized")
	}
	userID := middleware.ScopedUserID(scope, req.UserID)
	if userID == nil {
		return api.PaginatedResponse[dao.FundingSourceOption]{}, api.BadRequestError("user_id is required", nil)
	}
	// 2. 按用户分页读取钱包和套餐实例。
	page, size := api.NormalizePagination(req.Page, req.PageSize)
	rows, total, err := billingQuery(c).ListFundingSourceOptions(dao.ListOptions{Page: page, PageSize: size}, *userID)
	if err != nil {
		return api.PaginatedResponse[dao.FundingSourceOption]{}, billingHTTPError(err)
	}
	return api.PaginatedResponse[dao.FundingSourceOption]{Data: rows, Total: total, Page: page, PageSize: size}, nil
}

func accountUnix(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.Unix()
}

func billingQuery(c *app.Context) dao.AdminBillingQuery {
	return dao.NewAdminQuery(dao.NewContextWithContext(c.App, c.RequestContext())).Billing()
}

func notifyBudget(c *app.Context, owner core.QuotaOwner) {
	if bus := c.App.GetEventBus(); bus != nil {
		_ = events.PublishBudgetChanged(c.RequestContext(), bus, protocol.BudgetChanged{Owners: []core.QuotaOwner{owner}})
	}
}
