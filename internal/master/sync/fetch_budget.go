package sync

import (
	"context"
	"encoding/json"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/pkg/jsonrpc"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/VaalaCat/ai-gateway/internal/pkg/ws"
	"go.uber.org/zap"
)

type budgetLoader struct {
	application dao.AppProvider
	logger      *zap.Logger
}

// load 读取当前额度；查询失败的对象作为未知返回。
func (l budgetLoader) load(ctx context.Context, owners []billing.QuotaOwner) *protocol.BudgetData {
	if l.application == nil || len(owners) == 0 {
		return nil
	}
	// 1. 附带查询只使用原调用剩余时间的一部分，最多 200 毫秒。
	now := time.Now()
	timeout := 200 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, deadline.Sub(now)/2)
	}
	budgetCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	q := dao.NewAdminQuery(dao.NewContextWithContext(l.application, budgetCtx))
	data, err := loadBudget(q, owners, now)
	if err != nil && l.logger != nil {
		l.logger.Warn("读取计费额度失败", zap.Int("owner_count", len(data.Unavailable)), zap.Error(err))
	}
	return &data
}

// loadBudget 一次读取指定对象当前有效的规则及其当前周期用量。
func loadBudget(q dao.AdminQuery, owners []billing.QuotaOwner, at time.Time) (protocol.BudgetData, error) {
	// 1. 按对象去重，用户 ID 单独用于读取资金来源。
	var unique []billing.QuotaOwner
	var userIDs []uint
	seen := make(map[billing.QuotaOwner]bool, len(owners))
	for _, owner := range owners {
		if seen[owner] {
			continue
		}
		seen[owner] = true
		unique = append(unique, owner)
		if owner.OwnerType == billing.OwnerUser {
			userIDs = append(userIDs, owner.OwnerID)
		}
	}
	if len(unique) == 0 {
		return protocol.BudgetData{}, nil
	}
	// 2. 读取独立管理项及资金来源的额度，不混入历史或模板。
	unknown := protocol.BudgetData{Unavailable: unique}
	query := q.Billing()
	limits, err := query.ListQuotas(unique, at)
	if err != nil {
		return unknown, err
	}
	sources, err := query.ListFundingSourcesForUsers(userIDs, at)
	if err != nil {
		return unknown, err
	}
	// 3. 用同一时刻计算周期键，一批读取已有用量。
	keys := make([]billing.QuotaUsageKey, 0, len(limits))
	for _, quota := range limits {
		keys = append(keys, billing.QuotaUsageKey{QuotaID: quota.ID, PeriodStart: quota.Period.StartAt(at)})
	}
	for _, source := range sources {
		for _, quota := range source.Quotas {
			keys = append(keys, billing.QuotaUsageKey{QuotaID: quota.ID, PeriodStart: quota.Period.StartAt(at)})
		}
	}
	usages, err := query.LoadQuotaUsages(keys)
	if err != nil {
		return unknown, err
	}
	return protocol.BudgetData{Owners: unique, Sources: sources, Limits: limits, Usages: usages}, nil
}

// handleFetchBudget 处理已登记 Agent 的批量额度读取请求。
func (h *Hub) handleFetchBudget(ctx context.Context, conn *ws.Conn, req *jsonrpc.Request) {
	// 1. 校验对象类型、ID 和批量大小。
	if req.ID == nil {
		return
	}
	var params protocol.FetchBudgetRequest
	if err := json.Unmarshal(req.Params, &params); err != nil || len(params.Owners) == 0 || len(params.Owners) > protocol.FetchBudgetMaxOwners {
		conn.SendResponse(jsonrpc.NewErrorResponse(req.ID, jsonrpc.ErrInvalidParams, "invalid budget owners"))
		return
	}
	for _, owner := range params.Owners {
		switch owner.OwnerType {
		case billing.OwnerUser, billing.OwnerGroup, billing.OwnerToken, billing.OwnerChannel:
			if owner.OwnerID != 0 {
				continue
			}
		}
		conn.SendResponse(jsonrpc.NewErrorResponse(req.ID, jsonrpc.ErrInvalidParams, "invalid budget owner"))
		return
	}
	// 2. 将计费数据只返回给发起查询的 Agent。
	data := (budgetLoader{application: h.App, logger: h.Logger}).load(ctx, params.Owners)
	resp, err := jsonrpc.NewResponse(req.ID, data)
	if err != nil {
		conn.SendResponse(jsonrpc.NewErrorResponse(req.ID, jsonrpc.ErrInternal, "encode budget response"))
		return
	}
	conn.SendResponse(resp)
}
