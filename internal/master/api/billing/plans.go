package billing

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	core "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	masterbilling "github.com/VaalaCat/ai-gateway/internal/master/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"gorm.io/gorm"
)

type BillingListRequest struct {
	api.PaginationQuery
	IDs         string         `form:"ids"`
	UserID      uint           `form:"user_id"`
	OwnerType   core.OwnerType `form:"owner_type"`
	OwnerID     uint           `form:"owner_id"`
	QuotaID     uint           `form:"quota_id"`
	PeriodStart *int64         `form:"period_start"`
	Metric      core.Metric    `form:"metric"`
}

type PlanPurchaseRequest struct {
	api.IDPathRequest
	OperationID   string `json:"operation_id"`
	ExpectedPrice *int64 `json:"expected_price"`
}

type GrantSubscriptionRequest struct {
	api.IDPathRequest
	PlanID      uint   `json:"plan_id"`
	OperationID string `json:"operation_id"`
}

type PlanUpdateRequest struct {
	api.IDPathRequest
	models.Plan
}
type PlanPurchasableRequest struct {
	api.IDPathRequest
	Purchasable *bool `json:"purchasable" binding:"required"`
}
type FundingUpdateRequest struct {
	api.IDPathRequest
	Name      *string `json:"name"`
	Priority  *int    `json:"priority"`
	ExpiresAt *int64  `json:"expires_at"`
}

func (h *Handler) PublicPlans(c *app.Context, req BillingListRequest) (api.PaginatedResponse[models.Plan], error) {
	return listPlans(c, req, true)
}
func (h *Handler) AdminPlans(c *app.Context, req BillingListRequest) (api.PaginatedResponse[models.Plan], error) {
	return listPlans(c, req, false)
}
func listPlans(c *app.Context, req BillingListRequest, public bool) (api.PaginatedResponse[models.Plan], error) {
	opts, ids, err := billingList(req)
	if err != nil {
		return api.PaginatedResponse[models.Plan]{}, err
	}
	rows, total, err := billingQuery(c).ListPlanRecords(opts, ids, public)
	return billingPage(opts, rows, total), billingHTTPError(err)
}

func (h *Handler) Purchase(c *app.Context, req PlanPurchaseRequest) (api.Created[models.FundingSource], error) {
	if c.UserInfo == nil || c.UserInfo.UserID == 0 {
		return api.Created[models.FundingSource]{}, api.UnauthorizedError("unauthorized")
	}
	if req.ExpectedPrice == nil {
		return api.Created[models.FundingSource]{}, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	return openSubscription(c, masterbilling.OpenSubscriptionInput{UserID: c.UserInfo.UserID, PlanID: billingID(req.ID), OperationID: req.OperationID, ExpectedPrice: *req.ExpectedPrice})
}

func (h *Handler) Grant(c *app.Context, req GrantSubscriptionRequest) (api.Created[models.FundingSource], error) {
	return openSubscription(c, masterbilling.OpenSubscriptionInput{UserID: billingID(req.ID), PlanID: req.PlanID, OperationID: req.OperationID, Grant: true})
}

func openSubscription(c *app.Context, input masterbilling.OpenSubscriptionInput) (api.Created[models.FundingSource], error) {
	input.StartsAt = time.Now().UTC()
	ctx := dao.NewContextWithContext(c.App, c.RequestContext())
	source, err := masterbilling.OpenSubscription(ctx, input)
	if err != nil {
		return api.Created[models.FundingSource]{}, billingHTTPError(err)
	}
	notifyBudget(c, core.QuotaOwner{OwnerType: core.OwnerUser, OwnerID: input.UserID})
	row, err := dao.NewAdminQuery(ctx).Billing().GetFundingSource(source.ID)
	if err != nil {
		return api.Created[models.FundingSource]{}, billingHTTPError(err)
	}
	return api.Created[models.FundingSource]{Value: *row}, nil
}

func (h *Handler) GetPlan(c *app.Context, req api.IDPathRequest) (*models.Plan, error) {
	row, err := billingQuery(c).GetPlan(billingID(req.ID))
	return row, billingHTTPError(err)
}

func (h *Handler) CreatePlan(c *app.Context, req models.Plan) (api.Created[models.Plan], error) {
	req.ID = 0
	if err := validatePlanRequest(req); err != nil {
		return api.Created[models.Plan]{}, err
	}
	err := billingMutation(c).CreatePlan(&req)
	return api.Created[models.Plan]{Value: req}, billingHTTPError(err)
}

func (h *Handler) UpdatePlan(c *app.Context, req PlanUpdateRequest) (models.Plan, error) {
	req.Plan.ID = billingID(req.IDPathRequest.ID)
	if err := validatePlanRequest(req.Plan); err != nil {
		return models.Plan{}, err
	}
	return req.Plan, billingHTTPError(billingMutation(c).UpdatePlan(&req.Plan))
}

// SetPlanPurchasable 只更新套餐模板的购买开关。
func (h *Handler) SetPlanPurchasable(c *app.Context, req PlanPurchasableRequest) (api.StatusResponse, error) {
	return api.StatusResponse{Status: "ok"}, billingHTTPError(billingMutation(c).SetPlanPurchasable(billingID(req.ID), *req.Purchasable))
}

func (h *Handler) EndPlan(c *app.Context, req api.IDPathRequest) (api.StatusResponse, error) {
	return api.StatusResponse{Status: "ok"}, billingHTTPError(billingMutation(c).SetPlanPurchasable(billingID(req.ID), false))
}
func validatePlanRequest(plan models.Plan) error {
	if strings.TrimSpace(plan.Name) == "" || plan.Price < 0 || plan.DurationDays < 1 || plan.DurationDays > 36500 || len(plan.Quotas) == 0 {
		return billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	for _, quota := range plan.Quotas {
		if quota.Validate() != nil {
			return billingHTTPError(masterbilling.ErrInvalidQuota)
		}
	}
	return nil
}

func (h *Handler) FundingList(c *app.Context, req BillingListRequest) (api.PaginatedResponse[models.FundingSource], error) {
	opts, ids, err := billingList(req)
	if err != nil {
		return api.PaginatedResponse[models.FundingSource]{}, err
	}
	rows, total, err := billingQuery(c).ListFundingRecords(opts, ids, req.UserID)
	return billingPage(opts, rows, total), billingHTTPError(err)
}
func (h *Handler) GetFunding(c *app.Context, req api.IDPathRequest) (*models.FundingSource, error) {
	row, err := billingQuery(c).GetFundingSource(billingID(req.ID))
	return row, billingHTTPError(err)
}
func (h *Handler) UpdateFunding(c *app.Context, req FundingUpdateRequest) (*models.FundingSource, error) {
	id := billingID(req.ID)
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		return nil, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	row, err := billingMutation(c).UpdateFundingSource(id, req.Name, req.Priority, req.ExpiresAt)
	if err != nil {
		return nil, billingHTTPError(err)
	}
	notifyBudget(c, core.QuotaOwner{OwnerType: core.OwnerUser, OwnerID: row.UserID})
	return row, nil
}
func (h *Handler) EndFunding(c *app.Context, req api.IDPathRequest) (api.StatusResponse, error) {
	id := billingID(req.ID)
	row, err := billingQuery(c).GetFundingSource(id)
	if err != nil {
		return api.StatusResponse{}, billingHTTPError(err)
	}
	if row.IsWallet {
		return api.StatusResponse{}, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	if err := billingMutation(c).EndFundingSource(id, time.Now()); err != nil {
		return api.StatusResponse{}, billingHTTPError(err)
	}
	notifyBudget(c, core.QuotaOwner{OwnerType: core.OwnerUser, OwnerID: row.UserID})
	return api.StatusResponse{Status: "ok"}, nil
}

func billingMutation(c *app.Context) dao.AdminBillingMutation {
	return dao.NewAdminMutation(dao.NewContextWithContext(c.App, c.RequestContext())).Billing()
}
func billingID(s string) uint { n, _ := strconv.ParseUint(s, 10, strconv.IntSize); return uint(n) }
func billingList(req BillingListRequest) (dao.ListOptions, []uint, error) {
	page, size := api.NormalizePagination(req.Page, req.PageSize)
	var ids []uint
	if req.IDs != "" {
		for _, raw := range strings.Split(req.IDs, ",") {
			id := billingID(strings.TrimSpace(raw))
			if id == 0 || len(ids) >= 500 {
				return dao.ListOptions{}, nil, billingHTTPError(masterbilling.ErrInvalidQuota)
			}
			ids = append(ids, id)
		}
	}
	return dao.ListOptions{Page: page, PageSize: size}, ids, nil
}
func billingPage[T any](opts dao.ListOptions, rows []T, total int64) api.PaginatedResponse[T] {
	if rows == nil {
		rows = []T{}
	}
	return api.PaginatedResponse[T]{Data: rows, Total: total, Page: opts.Page, PageSize: opts.PageSize}
}

func billingHTTPError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, masterbilling.ErrInsufficientQuota):
		return api.ErrorWithCode(402, "insufficient_quota", "insufficient quota", nil)
	case errors.Is(err, masterbilling.ErrPlanUnavailable):
		return api.ErrorWithCode(http.StatusConflict, "plan_unavailable", "plan is unavailable", nil)
	case errors.Is(err, masterbilling.ErrPlanPriceChanged):
		return api.ErrorWithCode(http.StatusConflict, "plan_price_changed", "plan price changed", nil)
	case errors.Is(err, masterbilling.ErrInvalidQuota), errors.Is(err, dao.ErrQuotaOutOfRange):
		return api.ErrorWithCode(http.StatusBadRequest, "invalid_quota", "invalid quota", nil)
	case errors.Is(err, gorm.ErrRecordNotFound):
		return api.NotFoundError("not found")
	default:
		return api.ErrorWithCode(http.StatusServiceUnavailable, "billing_unavailable", "billing is unavailable", nil)
	}
}
