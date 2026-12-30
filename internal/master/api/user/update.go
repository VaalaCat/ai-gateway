package user

import (
	"strconv"
	"strings"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	mastersync "github.com/VaalaCat/ai-gateway/internal/master/sync"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"golang.org/x/crypto/bcrypt"
)

func isQuotaUpdateField(key string) bool {
	normalized := strings.ReplaceAll(key, "_", "")
	return strings.EqualFold(normalized, "quota") || strings.EqualFold(normalized, "usedquota")
}

func (h *Handler) Update(c *app.Context, req UpdateRequest) (models.User, error) {
	id, _ := strconv.ParseUint(req.ID, 10, 64)
	updates := req.Fields
	if updates == nil {
		updates = map[string]any{}
	}
	for key := range updates {
		if isQuotaUpdateField(key) {
			return models.User{}, api.BadRequestError("quota fields must be updated through the quota endpoint", nil)
		}
	}
	delete(updates, "id")

	daoCtx := dao.NewContextWithContext(c.App, c.RequestContext())
	q := dao.NewAdminQuery(daoCtx)
	m := dao.NewAdminMutation(daoCtx)

	oldUser, err := q.User().GetByID(uint(id))
	if err != nil {
		return models.User{}, api.NotFoundError(consts.ErrNotFound)
	}
	oldGroupID := oldUser.GroupID

	// Validate status if present
	if v, ok := updates["status"]; ok {
		if err := api.ValidateStatusValue(v); err != nil {
			return models.User{}, api.BadRequestError(err.Error(), err)
		}
	}

	// Validate group_id if present (must be a positive uint pointing to existing group)
	if raw, ok := updates["group_id"]; ok {
		fnum, ok := raw.(float64)
		if !ok {
			return models.User{}, api.BadRequestError("group_id must be number", nil)
		}
		if fnum < 0 || fnum != float64(uint(fnum)) {
			return models.User{}, api.BadRequestError("group_id must be non-negative integer", nil)
		}
		gid := uint(fnum)
		if gid == 0 {
			gid = 1
		}
		if _, err := q.UserGroup().GetByID(gid); err != nil {
			return models.User{}, api.BadRequestError("user_group not found", err)
		}
		updates["group_id"] = gid
	}

	if pw, ok := updates["password"]; ok && pw != nil {
		pwStr, ok := pw.(string)
		if !ok {
			return models.User{}, api.BadRequestError("password must be string", nil)
		}
		hashed, err := bcrypt.GenerateFromPassword([]byte(pwStr), bcrypt.DefaultCost)
		if err != nil {
			return models.User{}, api.InternalError("update user failed", err)
		}
		updates["password"] = string(hashed)
	}

	if err := m.User().Update(uint(id), updates); err != nil {
		return models.User{}, api.InternalError("update user failed", err)
	}

	user, err := q.User().GetByID(uint(id))
	if err != nil {
		return models.User{}, api.InternalError("update user failed", err)
	}
	user.Password = ""
	groupChanged := normalizedUserGroupID(oldGroupID) != normalizedUserGroupID(user.GroupID)
	if groupChanged && h.Bus != nil {
		if err := events.Publish(c.RequestContext(), h.Bus, events.UserSyncUpdateTopic,
			protocol.SyncedUser{ID: uint(id), GroupID: normalizedUserGroupID(user.GroupID)}); err != nil {
			return models.User{}, api.InternalError("publish user sync update failed", err)
		}
	}
	if h.Bus != nil && (groupChanged || oldUser.Role != user.Role) {
		if err := mastersync.NewAPISyncActions(h.Bus, nil).InvalidateUserRoleSet(c.RequestContext(), user.ID); err != nil {
			return models.User{}, api.InternalError("publish user API roles failed", err)
		}
	}

	balances, err := q.Billing().WalletBalances([]uint{user.ID})
	if err != nil {
		return models.User{}, api.InternalError("get wallet failed", err)
	}
	user.Quota, user.UsedQuota = balances[user.ID].Remaining, balances[user.ID].Used
	return *user, nil
}

func normalizedUserGroupID(groupID uint) uint {
	if groupID == 0 {
		return models.DefaultUserGroupID
	}
	return groupID
}
