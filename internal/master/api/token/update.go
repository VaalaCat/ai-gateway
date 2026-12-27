package token

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	apiaccessgrant "github.com/VaalaCat/ai-gateway/internal/master/api/api_access_grant"
	"github.com/VaalaCat/ai-gateway/internal/master/api/middleware"
	"github.com/VaalaCat/ai-gateway/internal/master/apirbac"
	mastersync "github.com/VaalaCat/ai-gateway/internal/master/sync"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"gorm.io/gorm"
)

// Update 查找令牌、校验并写入字段，随后发布同步事件。
func (h *Handler) Update(c *app.Context, req UpdateRequest) (models.Token, error) {
	// 1. 查找令牌并检查所属用户。
	id, _ := strconv.ParseUint(req.ID, 10, 64)
	scope := middleware.GetScope(c.Context)

	daoCtx := dao.NewContextWithContext(c.App, c.RequestContext())
	q := dao.NewAdminQuery(daoCtx)

	existing, err := q.Token().GetByID(uint(id))
	if err != nil {
		return models.Token{}, api.NotFoundError(consts.ErrNotFound)
	}

	if scope != nil && !scope.IsAdmin && scope.UserID != existing.UserID {
		return models.Token{}, api.NotFoundError(consts.ErrNotFound)
	}

	// 2. 解析角色，并按请求权限筛选和校验字段。
	updates := req.Fields
	if updates == nil {
		updates = map[string]any{}
	}
	delete(updates, "id")
	delete(updates, "key")
	apiRoleUpdate, err := parseAPIRoleUpdate(updates)
	if err != nil {
		return models.Token{}, api.BadRequestError(err.Error(), err)
	}
	delete(updates, "api_role_mode")
	delete(updates, "api_role_ids")

	if v, ok := updates["status"]; ok {
		if err := api.ValidateStatusValue(v); err != nil {
			return models.Token{}, api.BadRequestError(err.Error(), err)
		}
	}

	if scope != nil && !scope.IsAdmin {
		allowed := map[string]any{}
		if v, ok := updates["models"]; ok {
			if !q.Setting().LookupBool(consts.SettingKeyTokenModelWhitelistSelfService, false) {
				return models.Token{}, api.ErrorWithCode(
					http.StatusForbidden,
					"model_whitelist_edit_forbidden",
					"token model whitelist self-service is disabled",
					nil,
				)
			}
			allowed["models"] = v
		}
		if v, ok := updates["name"]; ok {
			allowed["name"] = v
		}
		if v, ok := updates["trace_enabled"]; ok {
			allowed["trace_enabled"] = v
		}
		if v, ok := updates["trace_mode"]; ok {
			allowed["trace_mode"] = v
		}
		if v, ok := updates["byok_only"]; ok {
			allowed["byok_only"] = v
		}
		if v, ok := updates["status"]; ok {
			if api.StatusEqualsEnabled(v) && existing.Status != consts.StatusEnabled {
				if err := validateTokenOwnerBalance(q.User(), existing.UserID); err != nil {
					return models.Token{}, err
				}
			}
			allowed["status"] = v
		}
		updates = allowed
	}

	if raw, ok := updates["trace_mode"]; ok {
		mode, err := normalizeTokenTraceMode(raw)
		if err != nil {
			return models.Token{}, err
		}
		updates["trace_mode"] = mode
	}

	if userIDRaw, ok := updates["user_id"]; ok {
		userID, err := normalizeUpdatedUserID(userIDRaw)
		if err != nil {
			return models.Token{}, api.BadRequestError("user_id must be a non-negative integer", err)
		}
		if userID == 0 {
			if existing.Name != "__system_test__" {
				return models.Token{}, api.BadRequestError("user_id=0 is only allowed for __system_test__", nil)
			}
		} else if _, err := q.User().GetByID(userID); err != nil {
			return models.Token{}, api.BadRequestError("invalid user_id", err)
		}
		updates["user_id"] = userID
	}

	if modelsRaw, ok := updates["models"]; ok {
		if err := validateTokenModels(modelsRaw); err != nil {
			return models.Token{}, err
		}
	}
	if raw, ok := updates["allowed_channel_ids"]; ok {
		ids, err := normalizeTokenAllowedChannelIDs(raw)
		if err != nil {
			return models.Token{}, err
		}
		updates["allowed_channel_ids"] = ids
	}

	// 3. 写入令牌列和角色绑定。
	deletedManagedRoleID, err := applyTokenUpdate(daoCtx, c.RequestContext(), scope, existing.ID, updates, apiRoleUpdate)
	if err != nil {
		if errors.Is(err, dao.ErrTokenNotFoundOrOwnershipChanged) {
			return models.Token{}, api.NotFoundError(consts.ErrNotFound)
		}
		if errors.Is(err, apirbac.ErrRoleOutsideUserSet) {
			return models.Token{}, api.ForbiddenError(err.Error())
		}
		if errors.Is(err, apirbac.ErrRoleNotAssignable) {
			return models.Token{}, api.BadRequestError(err.Error(), err)
		}
		return models.Token{}, api.InternalError("update token failed", err)
	}

	// 4. 读取已提交的令牌并发布同步事件。
	publishCtx, cancelPublish := context.WithTimeout(context.WithoutCancel(c.RequestContext()), 10*time.Second)
	defer cancelPublish()
	publishQuery := dao.NewAdminQuery(dao.NewContextWithContext(c.App, publishCtx))
	token, err := publishQuery.Token().GetByID(uint(id))
	if err != nil {
		return models.Token{}, api.InternalError("update token failed", err)
	}

	if err := events.PublishTokenUpdate(publishCtx, c.GetBus(), *token); err != nil {
		return models.Token{}, api.InternalError("publish token.update failed", err)
	}
	if apiRoleUpdate != nil {
		actions := mastersync.NewAPISyncActions(c.GetBus(), nil)
		query := publishQuery
		if deletedManagedRoleID != 0 {
			if err := actions.PublishRole(publishCtx, query, events.ActionDelete, deletedManagedRoleID); err != nil {
				return models.Token{}, api.InternalError("publish deleted managed API role failed", err)
			}
		}
		if err := actions.InvalidateTokenRoleSet(publishCtx, token.ID); err != nil {
			return models.Token{}, api.InternalError("publish token API roles failed", err)
		}
	}
	return *token, nil
}

// applyTokenUpdate 写入单把令牌的字段，校验并更新本次提交的角色绑定。
func applyTokenUpdate(
	daoCtx dao.Context,
	requestCtx context.Context,
	scope *middleware.RequestScope,
	tokenID uint,
	updates map[string]any,
	roleUpdate *APIRoleUpdateRequest,
) (uint, error) {
	// 1. 写入未涉及角色绑定的更新。
	if roleUpdate == nil {
		return 0, dao.NewAdminMutation(daoCtx).Token().Update(tokenID, updates)
	}
	// 2. 在事务内重新读取令牌，校验角色分配并写入令牌列和绑定。
	var deletedManagedRoleID uint
	err := dao.RunInCoreTx[dao.Context](daoCtx, func(txCtx dao.Context) error {
		query := dao.NewAdminQuery(txCtx)
		administrator := scope == nil || scope.IsAdmin
		current, err := query.Token().GetByID(tokenID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return dao.ErrTokenNotFoundOrOwnershipChanged
		}
		if err != nil {
			return err
		}
		if !administrator && current.UserID != scope.UserID {
			return dao.ErrTokenNotFoundOrOwnershipChanged
		}
		validator := apirbac.NewTokenRoleAssignmentValidator(query.User(), query.Token(), query.APIRBAC())
		if err := validator.Validate(requestCtx, current.UserID, roleUpdate.RoleIDs, administrator); err != nil {
			return err
		}
		updates["api_role_mode"] = roleUpdate.Mode
		tokens := dao.NewAdminMutation(txCtx).Token()
		if administrator {
			err = tokens.UpdateExisting(current.ID, updates)
		} else {
			err = tokens.UpdateOwned(current.ID, scope.UserID, updates)
		}
		if err != nil {
			return err
		}
		deletedManagedRoleID, err = replaceTokenAPIRoleBindings(txCtx, current.ID, roleUpdate)
		return err
	})
	return deletedManagedRoleID, err
}

// replaceTokenAPIRoleBindings 按角色模式替换令牌绑定，返回删除的托管角色 ID。
func replaceTokenAPIRoleBindings(txCtx dao.Context, tokenID uint, roleUpdate *APIRoleUpdateRequest) (uint, error) {
	// 1. 显式模式下替换自定义角色绑定。
	roles := dao.NewAdminMutation(txCtx).APIRBAC()
	if roleUpdate.Mode == models.APIRoleModeExplicit {
		return 0, roles.ReplaceCustomRoleBindingsByPrincipal(models.APIPrincipalToken, tokenID, roleUpdate.RoleIDs)
	}

	// 2. 继承模式下删除托管角色并清空令牌绑定。
	deletedID, err := apiaccessgrant.RemoveManagedRole(txCtx.GetCoreDB(), apiaccessgrant.PrincipalRef{
		Type: models.APIPrincipalToken,
		ID:   tokenID,
	})
	if err != nil {
		return 0, err
	}
	return deletedID, roles.ReplaceRoleBindingsByPrincipal(models.APIPrincipalToken, tokenID, nil)
}

func normalizeUpdatedUserID(v any) (uint, error) {
	switch n := v.(type) {
	case float64:
		if n < 0 || math.Trunc(n) != n {
			return 0, fmt.Errorf("invalid float64 user_id: %v", n)
		}
		return uint(n), nil
	case float32:
		if n < 0 || math.Trunc(float64(n)) != float64(n) {
			return 0, fmt.Errorf("invalid float32 user_id: %v", n)
		}
		return uint(n), nil
	case int:
		if n < 0 {
			return 0, fmt.Errorf("invalid int user_id: %d", n)
		}
		return uint(n), nil
	case int8:
		if n < 0 {
			return 0, fmt.Errorf("invalid int8 user_id: %d", n)
		}
		return uint(n), nil
	case int16:
		if n < 0 {
			return 0, fmt.Errorf("invalid int16 user_id: %d", n)
		}
		return uint(n), nil
	case int32:
		if n < 0 {
			return 0, fmt.Errorf("invalid int32 user_id: %d", n)
		}
		return uint(n), nil
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("invalid int64 user_id: %d", n)
		}
		return uint(n), nil
	case uint:
		return n, nil
	case uint8:
		return uint(n), nil
	case uint16:
		return uint(n), nil
	case uint32:
		return uint(n), nil
	case uint64:
		return uint(n), nil
	default:
		return 0, fmt.Errorf("unsupported user_id type %T", v)
	}
}
