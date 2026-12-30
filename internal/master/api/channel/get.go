package channel

import (
	"strconv"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
)

func (h *Handler) Get(c *app.Context, req api.IDPathRequest) (models.Channel, error) {
	id, _ := strconv.ParseUint(req.ID, 10, 64)

	daoCtx := dao.NewContextWithContext(c.App, c.RequestContext())
	q := dao.NewAdminQuery(daoCtx)

	channel, err := q.Channel().GetByID(uint(id))
	if err != nil {
		return models.Channel{}, api.NotFoundError(consts.ErrNotFound)
	}
	rows := []models.Channel{*channel}
	if err := loadChannelQuotas(q, rows, time.Now()); err != nil {
		return models.Channel{}, api.InternalError("load channel quotas failed", err)
	}
	return rows[0], nil
}
