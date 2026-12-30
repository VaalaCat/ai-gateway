package channel

import (
	"context"
	"fmt"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
)

func validateChannelBudget(disableAt int64, quotas []billing.QuotaSpec) error {
	if disableAt < 0 {
		return fmt.Errorf("disable_at must be non-negative")
	}
	for i, rule := range quotas {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("quota %d: %w", i, err)
		}
	}
	return nil
}

// loadChannelQuotas 批量为管理员的响应或导出填充有效规则，不带用量或编号。
func loadChannelQuotas(q dao.AdminQuery, channels []models.Channel, at time.Time) error {
	owners := make([]billing.QuotaOwner, 0, len(channels))
	for _, channel := range channels {
		owners = append(owners, billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: channel.ID})
	}
	rows, err := q.Billing().ListQuotas(owners, at)
	if err != nil {
		return err
	}
	byID := make(map[uint][]billing.QuotaSpec)
	for _, row := range rows {
		byID[row.OwnerID] = append(byID[row.OwnerID], row.QuotaSpec)
	}
	for i := range channels {
		channels[i].Quotas = byID[channels[i].ID]
	}
	return nil
}

// replaceChannelQuotas 在调用方写事务中修改渠道的当前规则。
func replaceChannelQuotas(ctx dao.Context, id uint, specs []billing.QuotaSpec, at time.Time) error {
	// 1. 以计量与周期匹配原规则；相同规则只改上限。
	owner := billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: id}
	old, err := dao.NewAdminQuery(ctx).Billing().ListQuotas([]billing.QuotaOwner{owner}, at)
	if err != nil {
		return err
	}
	m := dao.NewAdminMutation(ctx).Billing()
	kept := make(map[uint]bool, len(old))
	for _, spec := range specs {
		var existing billing.Quota
		for _, quota := range old {
			p, q := quota.Period, spec.Period
			if !kept[quota.ID] && quota.Metric == spec.Metric && p.Kind == q.Kind && p.Duration == q.Duration && p.Anchor.Equal(q.Anchor) && p.Anchor.Location().String() == q.Anchor.Location().String() {
				existing = quota
				break
			}
		}
		if existing.ID != 0 {
			kept[existing.ID] = true
			if existing.Limit != spec.Limit {
				if _, err := m.UpdateQuota(existing.ID, spec, at); err != nil {
					return err
				}
			}
			continue
		}
		if err := m.CreateQuota(&billing.Quota{OwnerType: owner.OwnerType, OwnerID: id, StartsAt: at, QuotaSpec: spec}); err != nil {
			return err
		}
	}
	// 2. 移除的规则记截止，保留之前请求所用的规则和用量。
	for _, quota := range old {
		if !kept[quota.ID] {
			if err := m.EndQuota(quota.ID, at); err != nil {
				return err
			}
		}
	}
	return nil
}

func notifyChannelQuotas(ctx context.Context, bus app.EventBus, ids []uint) {
	if bus == nil || len(ids) == 0 {
		return
	}
	owners := make([]billing.QuotaOwner, 0, len(ids))
	for _, id := range ids {
		owners = append(owners, billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: id})
	}
	_ = events.PublishBudgetChanged(ctx, bus, protocol.BudgetChanged{Owners: owners})
}
