package billing

import (
	"time"

	core "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	masterbilling "github.com/VaalaCat/ai-gateway/internal/master/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
)

type CreateQuotaRequest struct {
	OwnerType core.OwnerType `json:"owner_type"`
	OwnerID   uint           `json:"owner_id"`
	core.QuotaSpec
}
type UpdateQuotaRequest struct {
	api.IDPathRequest
	core.QuotaSpec
}
type CorrectQuotaUsageRequest struct {
	api.IDPathRequest
	PeriodStart *int64 `json:"period_start"`
	Used        *int64 `json:"used"`
}

func (h *Handler) Quotas(c *app.Context, req BillingListRequest) (api.PaginatedResponse[models.Quota], error) {
	opts, ids, err := billingList(req)
	if err != nil {
		return api.PaginatedResponse[models.Quota]{}, err
	}
	rows, total, err := billingQuery(c).ListQuotaRecords(opts, ids, core.QuotaOwner{OwnerType: req.OwnerType, OwnerID: req.OwnerID})
	return billingPage(opts, rows, total), billingHTTPError(err)
}
func (h *Handler) GetQuota(c *app.Context, req api.IDPathRequest) (*models.Quota, error) {
	row, err := billingQuery(c).GetQuotaRecord(billingID(req.ID))
	return row, billingHTTPError(err)
}
func (h *Handler) CreateQuota(c *app.Context, req CreateQuotaRequest) (api.Created[models.Quota], error) {
	var result api.Created[models.Quota]
	if req.OwnerID == 0 || req.QuotaSpec.Validate() != nil {
		return result, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	ctx := dao.NewContextWithContext(c.App, c.RequestContext())
	q := dao.NewAdminQuery(ctx)
	if req.OwnerType == core.OwnerFundingSource {
		var userID, quotaID uint
		err := dao.RunInCoreTx(ctx, func(tx dao.Context) error {
			m := dao.NewAdminMutation(tx).Billing()
			if _, err := m.LockBillingUser(0); err != nil {
				return err
			}
			source, err := dao.NewAdminQuery(tx).Billing().GetFundingSource(req.OwnerID)
			if err != nil {
				return err
			}
			now := time.Now().Truncate(time.Second)
			if source.IsWallet || source.StartsAt > now.Unix() || (source.ExpiresAt != 0 && source.ExpiresAt <= now.Unix()) {
				return masterbilling.ErrInvalidQuota
			}
			quota := core.Quota{OwnerType: req.OwnerType, OwnerID: source.ID, QuotaSpec: req.QuotaSpec, StartsAt: now}
			if source.ExpiresAt != 0 {
				quota.ExpiresAt = time.Unix(source.ExpiresAt, 0)
			}
			if quota.Period.Kind == core.PeriodInterval && quota.Period.Anchor.IsZero() {
				quota.Period.Anchor = now.UTC()
			}
			if err := m.CreateQuota(&quota); err != nil {
				return err
			}
			userID, quotaID = source.UserID, quota.ID
			return nil
		})
		if err != nil {
			return result, billingHTTPError(err)
		}
		notifyBudget(c, core.QuotaOwner{OwnerType: core.OwnerUser, OwnerID: userID})
		row, err := q.Billing().GetQuotaRecord(quotaID)
		if err != nil {
			return result, billingHTTPError(err)
		}
		return api.Created[models.Quota]{Value: *row}, nil
	}
	var err error
	switch req.OwnerType {
	case core.OwnerUser:
		_, err = q.User().GetByID(req.OwnerID)
	case core.OwnerGroup:
		_, err = q.UserGroup().GetByID(req.OwnerID)
	case core.OwnerToken:
		_, err = q.Token().GetByID(req.OwnerID)
	case core.OwnerChannel:
		_, err = q.Channel().GetByID(req.OwnerID)
	default:
		err = masterbilling.ErrInvalidQuota
	}
	if err != nil {
		return result, billingHTTPError(err)
	}
	quota := core.Quota{OwnerType: req.OwnerType, OwnerID: req.OwnerID, QuotaSpec: req.QuotaSpec, StartsAt: time.Now()}
	if err := dao.NewAdminMutation(ctx).Billing().CreateQuota(&quota); err != nil {
		return result, billingHTTPError(err)
	}
	notifyBudget(c, core.QuotaOwner{OwnerType: req.OwnerType, OwnerID: req.OwnerID})
	row, err := q.Billing().GetQuotaRecord(quota.ID)
	if err != nil {
		return result, billingHTTPError(err)
	}
	return api.Created[models.Quota]{Value: *row}, nil
}

func (h *Handler) UpdateQuota(c *app.Context, req UpdateQuotaRequest) (*models.Quota, error) {
	if req.QuotaSpec.Validate() != nil {
		return nil, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	id, err := changeQuota(c, billingID(req.ID), func(m dao.AdminBillingMutation, id uint, now time.Time) (uint, error) {
		return m.UpdateQuota(id, req.QuotaSpec, now)
	})
	if err != nil {
		return nil, err
	}
	row, err := billingQuery(c).GetQuotaRecord(id)
	return row, billingHTTPError(err)
}
func (h *Handler) EndQuota(c *app.Context, req api.IDPathRequest) (api.StatusResponse, error) {
	_, err := changeQuota(c, billingID(req.ID), func(m dao.AdminBillingMutation, id uint, now time.Time) (uint, error) { return id, m.EndQuota(id, now) })
	return api.StatusResponse{Status: "ok"}, err
}
func (h *Handler) CorrectQuotaUsage(c *app.Context, req CorrectQuotaUsageRequest) (api.StatusResponse, error) {
	if req.Used == nil || req.PeriodStart == nil {
		return api.StatusResponse{}, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	_, err := changeQuota(c, billingID(req.ID), func(m dao.AdminBillingMutation, id uint, now time.Time) (uint, error) {
		return id, m.SetQuotaUsage(id, now, *req.PeriodStart, *req.Used)
	})
	return api.StatusResponse{Status: "ok"}, err
}

// changeQuota 修改额度并在提交后通知对应对象。
func changeQuota(c *app.Context, id uint, change func(dao.AdminBillingMutation, uint, time.Time) (uint, error)) (uint, error) {
	// 1. 读取规则与归属，钱包不通过通用额度入口调整。
	if id == 0 {
		return 0, billingHTTPError(masterbilling.ErrInvalidQuota)
	}
	ctx := dao.NewContextWithContext(c.App, c.RequestContext())
	var owner core.QuotaOwner
	var nextID uint
	err := dao.RunInCoreTx(ctx, func(tx dao.Context) error {
		q, m := dao.NewAdminQuery(tx).Billing(), dao.NewAdminMutation(tx).Billing()
		if _, err := m.LockBillingUser(0); err != nil {
			return err
		}
		row, err := q.GetQuotaRecord(id)
		if err != nil {
			return err
		}
		owner = core.QuotaOwner{OwnerType: row.OwnerType, OwnerID: row.OwnerID}
		if row.OwnerType == core.OwnerFundingSource {
			source, err := q.GetFundingSource(row.OwnerID)
			if err != nil {
				return err
			}
			if source.IsWallet {
				return masterbilling.ErrInvalidQuota
			}
			owner = core.QuotaOwner{OwnerType: core.OwnerUser, OwnerID: source.UserID}
		}
		nextID, err = change(m, id, time.Now())
		return err
	})
	if err != nil {
		return 0, billingHTTPError(err)
	}
	// 2. 提交后通知受影响的对象。
	notifyBudget(c, owner)
	return nextID, nil
}

func (h *Handler) QuotaUsages(c *app.Context, req BillingListRequest) (api.PaginatedResponse[dao.QuotaUsageRecord], error) {
	opts, _, err := billingList(req)
	if err != nil {
		return api.PaginatedResponse[dao.QuotaUsageRecord]{}, err
	}
	rows, total, err := billingQuery(c).ListQuotaUsageRecords(opts, core.QuotaOwner{OwnerType: req.OwnerType, OwnerID: req.OwnerID}, req.QuotaID, req.PeriodStart, req.Metric)
	return billingPage(opts, rows, total), billingHTTPError(err)
}
