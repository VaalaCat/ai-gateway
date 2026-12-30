package user

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"gorm.io/gorm"
)

func (h *Handler) UpdateQuota(c *app.Context, req UpdateQuotaRequest) (api.StatusResponse, error) {
	if req.Delta == nil {
		return api.StatusResponse{}, api.BadRequestError("delta is required", nil)
	}
	delta := *req.Delta

	id, _ := strconv.ParseUint(req.ID, 10, 64)

	daoCtx := dao.NewContextWithContext(c.App, c.RequestContext())
	err := dao.RunInCoreTx(daoCtx, func(tx dao.Context) error {
		m := dao.NewAdminMutation(tx).Billing()
		if _, err := m.EnsureWallet(uint(id), 0, 0); err != nil {
			return err
		}
		return m.AdjustWallet(uint(id), delta)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return api.StatusResponse{}, api.NotFoundError(consts.ErrNotFound)
		}
		if errors.Is(err, dao.ErrQuotaOutOfRange) {
			return api.StatusResponse{}, api.ErrorWithCode(http.StatusBadRequest, "invalid_quota", "invalid quota", nil)
		}
		return api.StatusResponse{}, api.ErrorWithCode(http.StatusServiceUnavailable, "billing_unavailable", "billing is unavailable", nil)
	}
	if h.Bus != nil {
		_ = events.PublishBudgetChanged(c.RequestContext(), h.Bus, protocol.BudgetChanged{Owners: []billing.QuotaOwner{{OwnerType: billing.OwnerUser, OwnerID: uint(id)}}})
	}
	return api.StatusResponse{Status: "ok"}, nil
}
