package user

import (
	"strconv"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
)

func (h *Handler) Get(c *app.Context, req api.IDPathRequest) (models.User, error) {
	id, _ := strconv.ParseUint(req.ID, 10, 64)

	daoCtx := dao.NewContextWithContext(c.App, c.RequestContext())
	q := dao.NewAdminQuery(daoCtx)

	user, err := q.User().GetByID(uint(id))
	if err != nil {
		return models.User{}, api.NotFoundError(consts.ErrNotFound)
	}
	user.Password = ""
	balances, err := q.Billing().WalletBalances([]uint{user.ID})
	if err != nil {
		return models.User{}, api.InternalError("get wallet failed", err)
	}
	user.Quota, user.UsedQuota = balances[user.ID].Remaining, balances[user.ID].Used
	return *user, nil
}
