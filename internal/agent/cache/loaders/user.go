package loaders

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/VaalaCat/ai-gateway/internal/agent/cache/entitycache"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
)

// UserLoader 通过 sync.fetchEntity 拉取 SyncedUser。
// 同时写入响应附带的用户权益。
type UserLoader struct {
	Client         app.WSClient
	BudgetReceiver func() func(protocol.BudgetData)
}

// Load 实现 entitycache.Loader[uint, *protocol.SyncedUser]。
func (l *UserLoader) Load(ctx context.Context, id uint) (*protocol.SyncedUser, error) {
	var receiveBudget func(protocol.BudgetData)
	if l.BudgetReceiver != nil {
		receiveBudget = l.BudgetReceiver()
	}
	resp, err := fetchEntity(ctx, l.Client, events.EntityUser, strconv.FormatUint(uint64(id), 10))
	if err != nil {
		return nil, err
	}
	if !resp.Found {
		return nil, entitycache.ErrNotFound
	}
	var u protocol.SyncedUser
	if err := json.Unmarshal(resp.Data, &u); err != nil {
		return nil, err
	}
	if receiveBudget != nil && len(resp.Side) > 0 {
		var data protocol.BudgetData
		if json.Unmarshal(resp.Side, &data) == nil {
			receiveBudget(data)
		}
	}
	return &u, nil
}
