package sync

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"go.uber.org/zap"
)

var _ app.Publisher = (*Publisher)(nil)

// broadcaster 是 Publisher 对 sync hub 的最小依赖：向所有已连接 agent 推送通知，
// 或向单个 agent 定向推送。收窄成接口便于测试注入 fake 捕获广播；生产实现是 *Hub。
type broadcaster interface {
	Broadcast(method string, params any)
	NotifyAgent(agentID, method string, params any)
}

type Publisher struct {
	hub     broadcaster
	bus     app.EventBus
	version *atomic.Int64
	logger  *zap.Logger
	pushMu  sync.Mutex
}

func NewPublisher(hub *Hub, bus app.EventBus, version *atomic.Int64, logger *zap.Logger) *Publisher {
	return &Publisher{hub: hub, bus: bus, version: version, logger: logger}
}

func (p *Publisher) Start() {
	subscribeTopic(p, events.EntityToken, events.ActionCreate, events.TokenCreateTopic)
	subscribeTopic(p, events.EntityToken, events.ActionUpdate, events.TokenUpdateTopic)
	subscribeTopic(p, events.EntityToken, events.ActionDelete, events.TokenDeleteTopic)

	subscribeTopic(p, events.EntityChannel, events.ActionCreate, events.ChannelCreateTopic)
	subscribeTopic(p, events.EntityChannel, events.ActionUpdate, events.ChannelUpdateTopic)
	subscribeTopic(p, events.EntityChannel, events.ActionDelete, events.ChannelDeleteTopic)

	subscribeTopic(p, events.EntityModel, events.ActionCreate, events.ModelCreateTopic)
	subscribeTopic(p, events.EntityModel, events.ActionUpdate, events.ModelUpdateTopic)
	subscribeTopic(p, events.EntityModel, events.ActionDelete, events.ModelDeleteTopic)

	subscribeTopic(p, events.EntitySetting, events.ActionUpdate, events.SettingUpdateTopic)

	subscribeTopic(p, events.EntityAgent, events.ActionCreate, events.AgentCreateTopic)
	subscribeTopic(p, events.EntityAgent, events.ActionUpdate, events.AgentUpdateTopic)
	subscribeTopic(p, events.EntityAgent, events.ActionDelete, events.AgentDeleteTopic)

	subscribeTopic(p, events.EntityAgentRoute, events.ActionCreate, events.AgentRouteCreateTopic)
	subscribeTopic(p, events.EntityAgentRoute, events.ActionUpdate, events.AgentRouteUpdateTopic)
	subscribeTopic(p, events.EntityAgentRoute, events.ActionDelete, events.AgentRouteDeleteTopic)

	subscribeTopic(p, events.EntityRequestLimiter, events.ActionCreate, events.RequestLimiterCreateTopic)
	subscribeTopic(p, events.EntityRequestLimiter, events.ActionUpdate, events.RequestLimiterUpdateTopic)
	subscribeTopic(p, events.EntityRequestLimiter, events.ActionDelete, events.RequestLimiterDeleteTopic)
	subscribeTopic(p, events.EntityLimiterBinding, events.ActionCreate, events.LimiterBindingCreateTopic)
	subscribeTopic(p, events.EntityLimiterBinding, events.ActionUpdate, events.LimiterBindingUpdateTopic)
	subscribeTopic(p, events.EntityLimiterBinding, events.ActionDelete, events.LimiterBindingDeleteTopic)

	subscribeTopic(p, events.EntityModelRouting, events.ActionCreate, events.ModelRoutingCreateTopic)
	subscribeTopic(p, events.EntityModelRouting, events.ActionUpdate, events.ModelRoutingUpdateTopic)
	subscribeTopic(p, events.EntityModelRouting, events.ActionDelete, events.ModelRoutingDeleteTopic)

	subscribeTopic(p, events.EntityUserGroup, events.ActionCreate, events.UserGroupCreateTopic)
	subscribeTopic(p, events.EntityUserGroup, events.ActionUpdate, events.UserGroupUpdateTopic)
	subscribeTopic(p, events.EntityUserGroup, events.ActionDelete, events.UserGroupDeleteTopic)

	subscribeTopic(p, events.EntityUser, events.ActionUpdate, events.UserSyncUpdateTopic)
	subscribeTopic(p, events.EntityUser, events.ActionDelete, events.UserSyncDeleteTopic)

	subscribeTopic(p, events.EntityPrivateChannel, events.ActionInvalidate, events.PrivateChannelInvalidateTopic)

	subscribeTopic(p, events.EntityScript, events.ActionCreate, events.ScriptCreateTopic)
	subscribeTopic(p, events.EntityScript, events.ActionUpdate, events.ScriptUpdateTopic)
	subscribeTopic(p, events.EntityScript, events.ActionDelete, events.ScriptDeleteTopic)

	subscribeTopic(p, events.EntityAPIService, events.ActionCreate, events.APIServiceCreateTopic)
	subscribeTopic(p, events.EntityAPIService, events.ActionUpdate, events.APIServiceUpdateTopic)
	subscribeTopic(p, events.EntityAPIService, events.ActionDelete, events.APIServiceDeleteTopic)
	subscribeTopic(p, events.EntityAPIRoute, events.ActionCreate, events.APIRouteCreateTopic)
	subscribeTopic(p, events.EntityAPIRoute, events.ActionUpdate, events.APIRouteUpdateTopic)
	subscribeTopic(p, events.EntityAPIRoute, events.ActionDelete, events.APIRouteDeleteTopic)
	subscribeTopic(p, events.EntityAPIUpstream, events.ActionCreate, events.APIUpstreamCreateTopic)
	subscribeTopic(p, events.EntityAPIUpstream, events.ActionUpdate, events.APIUpstreamUpdateTopic)
	subscribeTopic(p, events.EntityAPIUpstream, events.ActionDelete, events.APIUpstreamDeleteTopic)
	subscribeTopic(p, events.EntityAPIRole, events.ActionCreate, events.APIRoleCreateTopic)
	subscribeTopic(p, events.EntityAPIRole, events.ActionUpdate, events.APIRoleUpdateTopic)
	subscribeTopic(p, events.EntityAPIRole, events.ActionDelete, events.APIRoleDeleteTopic)
	subscribeTopic(p, events.EntityUserAPIRoleSet, events.ActionInvalidate, events.UserAPIRolesSyncedTopic)
	subscribeTopic(p, events.EntityUserGroupAPIRoleSet, events.ActionUpdate, events.UserGroupAPIRolesSyncedTopic)
	subscribeTopic(p, events.EntityUserGroupAPIRoleSet, events.ActionDelete, events.UserGroupAPIRolesDeletedTopic)
	subscribeTopic(p, events.EntityTokenAPIRoleSet, events.ActionInvalidate, events.TokenAPIRolesSyncedTopic)

	if _, err := events.Subscribe(p.bus, events.QuotaUsagesSyncTopic, func(_ context.Context, m protocol.QuotaUsagesSync) error {
		if m.AgentID != "" && len(m.Usages) > 0 {
			p.hub.NotifyAgent(m.AgentID, consts.RPCSyncQuotaUsages, m.Usages)
		}
		return nil
	}); err != nil {
		p.logger.Error("subscribe quota usages sync failed", zap.Error(err))
	}
	if _, err := events.Subscribe(p.bus, events.BudgetChangedTopic, func(_ context.Context, m protocol.BudgetChanged) error {
		if len(m.Owners) > 0 {
			p.hub.Broadcast(consts.RPCSyncBudgetChanged, m)
		}
		return nil
	}); err != nil {
		p.logger.Error("subscribe budget change failed", zap.Error(err))
	}
}

func subscribeTopic[T any](p *Publisher, entity, action string, topic events.Topic[T]) {
	_, err := events.Subscribe(p.bus, topic, func(_ context.Context, payload T) error {
		data, err := json.Marshal(payload)
		if err != nil {
			p.logger.Error("marshal sync payload failed", zap.Error(err))
			return nil
		}

		// behavior change: version allocation and wire enqueue share one
		// Publisher lock, so every Agent observes strictly increasing versions.
		p.pushMu.Lock()
		newVersion := p.version.Add(1)
		push := protocol.SyncPushParams{
			Entity:  entity,
			Action:  action,
			Data:    data,
			Version: newVersion,
		}
		p.hub.Broadcast(consts.RPCSyncPush, push)
		p.pushMu.Unlock()
		p.logger.Info("sync.push broadcast",
			zap.String("entity", entity),
			zap.String("action", action),
			zap.Int64("version", newVersion),
		)
		return nil
	})
	if err != nil {
		p.logger.Error("subscribe sync source failed",
			zap.String("entity", entity),
			zap.String("action", action),
			zap.Error(err),
		)
	}
}
