package sync

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"gorm.io/gorm"
)

// tokenFetchHandler 处理 sync.fetchEntity 的 entity=token 路径。
// Side 附带用户、专属路由和计费数据。
type tokenFetchHandler struct{ budget budgetLoader }

func (h tokenFetchHandler) Fetch(ctx context.Context, q dao.AdminQuery, key string) (
	json.RawMessage, json.RawMessage, bool, error,
) {
	if err := context.Cause(ctx); err != nil {
		return nil, nil, false, err
	}
	token, err := q.Token().GetByKey(key)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, false, nil
	}
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, nil, false, cause
		}
		return nil, nil, false, err
	}
	data, err := json.Marshal(token)
	if err != nil {
		return nil, nil, false, err
	}
	routings, err := q.ModelRouting().ListByToken(token.ID)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, nil, false, cause
		}
		return nil, nil, false, err
	}
	var user *protocol.SyncedUser
	// behavior change: UserID=0 is a system-token sentinel and has no owner row.
	if token.UserID > 0 {
		user, err = findSyncedUser(q, token.UserID)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return nil, nil, false, cause
			}
			return nil, nil, false, err
		}
	}
	owners := []billing.QuotaOwner{{OwnerType: billing.OwnerToken, OwnerID: token.ID}}
	if user != nil {
		owners = append(owners, billing.QuotaOwner{OwnerType: billing.OwnerUser, OwnerID: user.ID})
	}
	budget := h.budget.load(ctx, owners)
	side, err := json.Marshal(protocol.TokenFetchSide{
		SchemaVersion: protocol.TokenFetchSideSchemaV1,
		User:          user,
		TokenRoutings: routingMap(routings),
		Budget:        budget,
	})
	if err != nil {
		return nil, nil, false, err
	}
	return data, side, true, nil
}

func findSyncedUser(q dao.AdminQuery, userID uint) (*protocol.SyncedUser, error) {
	user, err := q.User().GetByID(userID)
	if err != nil {
		return nil, err
	}
	gid := user.GroupID
	if gid == 0 {
		gid = 1
	}
	return &protocol.SyncedUser{ID: user.ID, GroupID: gid}, nil
}
