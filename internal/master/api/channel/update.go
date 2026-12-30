package channel

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func (h *Handler) Update(c *app.Context, req UpdateRequest) (models.Channel, error) {
	id, _ := strconv.ParseUint(req.ID, 10, 64)

	daoCtx := dao.NewContextWithContext(c.App, c.RequestContext())
	patch, err := ParseChannelPatch(req.Fields)
	if err != nil {
		return models.Channel{}, channelInputAPIError(err)
	}
	if id == 0 {
		return models.Channel{}, api.NotFoundError(consts.ErrNotFound)
	}
	var channel *models.Channel
	err = dao.RunInCoreTx(daoCtx, func(tx dao.Context) error {
		q, m := dao.NewAdminQuery(tx), dao.NewAdminMutation(tx)
		if _, err := m.Billing().LockBillingUser(0); err != nil {
			return err
		}
		var err error
		channel, err = q.Channel().GetByID(uint(id))
		if err != nil {
			return err
		}
		if err := patch.Apply(channel); err != nil {
			return channelInputAPIError(err)
		}
		if len(patch.assignments) > 0 {
			if err := m.Channel().Update(channel.ID, patch.Assignments()); err != nil {
				return err
			}
		}
		at := time.Now()
		if patch.quotas != nil {
			if err := replaceChannelQuotas(tx, channel.ID, patch.quotas, at); err != nil {
				return err
			}
		}
		channel, err = q.Channel().GetByID(channel.ID)
		if err != nil {
			return err
		}
		rows := []models.Channel{*channel}
		if err := loadChannelQuotas(q, rows, at); err != nil {
			return err
		}
		channel = &rows[0]
		return nil
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Channel{}, api.NotFoundError(consts.ErrNotFound)
		}
		var apiErr *api.APIError
		if errors.As(err, &apiErr) {
			return models.Channel{}, err
		}
		return models.Channel{}, api.InternalError("update channel failed", err)
	}
	if patch.quotas != nil {
		notifyChannelQuotas(context.Background(), c.GetBus(), []uint{channel.ID})
	}
	synced := *channel
	synced.Quotas = nil
	if err := events.PublishChannelUpdate(context.Background(), c.GetBus(), synced); err != nil {
		// behavior change: a committed update remains successful when cache notification is delayed.
		if c.Logger != nil {
			c.Logger.Warn("publish channel.update failed after commit", zap.Uint("channel_id", channel.ID), zap.Error(err))
		}
	}
	return *channel, nil
}
