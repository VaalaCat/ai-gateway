package token

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/master/api/middleware"
	"github.com/VaalaCat/ai-gateway/internal/master/apirbac"
	mastersync "github.com/VaalaCat/ai-gateway/internal/master/sync"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"go.uber.org/zap"
)

const maxTokenBatchEditIDs = 500

// UnmarshalJSON 解析批量修改请求并校验原始 ID 列表中的每一项。
func (r *BatchEditRequest) UnmarshalJSON(data []byte) error {
	// 1. 解析字段和原始 ID 列表。
	var body struct {
		IDs    []json.RawMessage `json:"ids"`
		Fields map[string]any    `json:"fields"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return err
	}

	// 2. 按请求顺序校验并转换 ID。
	ids := make([]uint, len(body.IDs))
	for index, rawID := range body.IDs {
		if err := json.Unmarshal(rawID, &ids[index]); err != nil || ids[index] == 0 {
			return fmt.Errorf("ids[%d] must be a positive integer", index)
		}
	}
	*r = BatchEditRequest{
		IDs:    ids,
		Fields: body.Fields,
	}
	return nil
}

// BatchEdit 校验批量修改请求，在同一事务内写入令牌及角色绑定，提交后发布更新。
func (h *Handler) BatchEdit(c *app.Context, req BatchEditRequest) (BatchEditResponse, error) {
	// 1. 校验 ID 和字段，确定请求可修改的令牌归属。
	ids, err := normalizeTokenBatchEditIDs(req.IDs)
	if err != nil {
		return BatchEditResponse{}, err
	}
	if len(req.Fields) == 0 {
		return BatchEditResponse{}, api.BadRequestError("fields cannot be empty", nil)
	}
	scope := middleware.GetScope(c.Context)
	var userID *uint
	if scope != nil && !scope.IsAdmin {
		userID = &scope.UserID
	}
	requestCtx := c.RequestContext()
	daoCtx := dao.NewContextWithContext(c.App, requestCtx)

	// 2. 在事务内校验字段、所属用户、余额和角色，写入并读取更新后的令牌。
	var updatedTokens []models.Token
	var roleUpdate *APIRoleUpdateRequest
	deletedManagedRoles := make(map[uint]uint)
	err = dao.RunInTx(daoCtx, func(txCtx dao.Context) error {
		query := dao.NewAdminQuery(txCtx)
		updates, roles, err := parseTokenBatchEditFields(query.Setting(), req.Fields, userID == nil)
		if err != nil {
			return err
		}
		roleUpdate = roles
		tokens, err := query.Token().ListByIDsForUpdate(ids, userID)
		if err != nil {
			return err
		}
		if len(tokens) != len(ids) {
			return api.NotFoundError(fmt.Sprintf("one or more tokens not found: requested %d, found %d", len(ids), len(tokens)))
		}
		if userID != nil && api.StatusEqualsEnabled(updates["status"]) {
			for _, token := range tokens {
				if token.Status != consts.StatusEnabled {
					if err := validateTokenOwnerBalance(query.User(), *userID); err != nil {
						return err
					}
					break
				}
			}
		}
		if roleUpdate != nil {
			validator := apirbac.NewTokenRoleAssignmentValidator(query.User(), query.Token(), query.APIRBAC())
			if err := validator.Validate(requestCtx, tokens[0].UserID, roleUpdate.RoleIDs, userID == nil); err != nil {
				return err
			}
		}
		rows, err := dao.NewAdminMutation(txCtx).Token().UpdateByIDs(ids, updates)
		if err != nil {
			return err
		}
		if rows != int64(len(ids)) {
			return fmt.Errorf("batch edit token rows affected mismatch: got %d, want %d", rows, len(ids))
		}
		if roleUpdate != nil {
			for _, id := range ids {
				deletedID, err := replaceTokenAPIRoleBindings(txCtx, id, roleUpdate)
				if err != nil {
					return err
				}
				if deletedID != 0 {
					deletedManagedRoles[id] = deletedID
				}
			}
		}
		updatedTokens, err = query.Token().ListByIDs(ids)
		if err != nil {
			return err
		}
		if len(updatedTokens) != len(ids) {
			return fmt.Errorf("batch edit token row count mismatch: got %d, want %d", len(updatedTokens), len(ids))
		}
		return nil
	})
	if err != nil {
		var apiErr *api.APIError
		switch {
		case errors.As(err, &apiErr):
			return BatchEditResponse{}, apiErr
		case errors.Is(err, apirbac.ErrRoleOutsideUserSet):
			return BatchEditResponse{}, api.ForbiddenError(err.Error())
		case errors.Is(err, apirbac.ErrRoleNotAssignable):
			return BatchEditResponse{}, api.BadRequestError(err.Error(), err)
		default:
			return BatchEditResponse{}, api.InternalError("batch edit tokens failed", err)
		}
	}

	// 3. 按 ID 升序发布令牌更新和角色同步事件。
	slices.SortFunc(updatedTokens, func(a, b models.Token) int { return cmp.Compare(a.ID, b.ID) })
	publishCtx, cancelPublish := context.WithTimeout(context.WithoutCancel(requestCtx), 10*time.Second)
	defer cancelPublish()
	bus := c.GetBus()
	actions := mastersync.NewAPISyncActions(bus, nil)
	publishQuery := dao.NewAdminQuery(dao.NewContextWithContext(c.App, publishCtx))
	for _, token := range updatedTokens {
		if err := events.PublishTokenUpdate(publishCtx, bus, token); err != nil && c.Logger != nil {
			c.Logger.Warn("publish token.update failed after commit", zap.Uint("token_id", token.ID), zap.Error(err))
		}
		if roleUpdate != nil {
			var err error
			if deletedID := deletedManagedRoles[token.ID]; deletedID != 0 {
				err = actions.PublishRole(publishCtx, publishQuery, events.ActionDelete, deletedID)
			}
			err = errors.Join(err, actions.InvalidateTokenRoleSet(publishCtx, token.ID))
			if err != nil && c.Logger != nil {
				c.Logger.Warn("publish token API role sync failed after commit", zap.Uint("token_id", token.ID), zap.Error(err))
			}
		}
	}
	return BatchEditResponse{
		UpdatedCount: len(ids),
		UpdatedIDs:   ids,
	}, nil
}

// normalizeTokenBatchEditIDs 校验 ID 列表，去重并按数字排序。
func normalizeTokenBatchEditIDs(rawIDs []uint) ([]uint, error) {
	// 1. 按原始下标校验 ID 并去重。
	if len(rawIDs) == 0 {
		return nil, api.BadRequestError("ids cannot be empty", nil)
	}
	unique := make(map[uint]struct{}, len(rawIDs))
	for index, id := range rawIDs {
		if id == 0 {
			return nil, api.BadRequestError(fmt.Sprintf("ids[%d] must be a positive integer", index), nil)
		}
		unique[id] = struct{}{}
	}

	// 2. 检查去重后的数量并排序。
	if len(unique) > maxTokenBatchEditIDs {
		return nil, api.BadRequestError("ids cannot contain more than 500 unique values", nil)
	}
	return slices.Sorted(maps.Keys(unique)), nil
}

// parseTokenBatchEditFields 校验批量字段权限和值，拆出待写入的列和角色绑定。
func parseTokenBatchEditFields(settings dao.AdminSettingQuery, fields map[string]any, administrator bool) (map[string]any, *APIRoleUpdateRequest, error) {
	// 1. 检查字段是否可批量修改以及请求是否有权限。
	fieldNames := slices.Sorted(maps.Keys(fields))
	for _, field := range fieldNames {
		allowed := true
		switch field {
		case "name", "user_id", "key":
			return nil, nil, api.BadRequestError(fmt.Sprintf("token field %q is not batch-editable", field), nil)
		case "status", "trace_enabled", "trace_mode", "byok_only":
		case "models":
			allowed = administrator || settings.LookupBool(consts.SettingKeyTokenModelWhitelistSelfService, false)
		case "expired_at", "allowed_channel_ids", "api_role_mode", "api_role_ids":
			allowed = administrator
		default:
			return nil, nil, api.BadRequestError(fmt.Sprintf("unknown token field %q", field), nil)
		}
		if !allowed {
			return nil, nil, api.BadRequestError(fmt.Sprintf("token field %q is not allowed", field), nil)
		}
	}

	// 2. 校验角色字段对和各列的值。
	roleUpdate, err := parseAPIRoleUpdate(fields)
	if err != nil {
		return nil, nil, api.BadRequestError(err.Error(), err)
	}
	updates := make(map[string]any, len(fields))
	for _, field := range fieldNames {
		value := fields[field]
		switch field {
		case "api_role_mode", "api_role_ids":
			continue
		case "status":
			if err := api.ValidateStatusValue(value); err != nil {
				return nil, nil, api.BadRequestError(err.Error(), err)
			}
		case "models":
			if err := validateTokenModels(value); err != nil {
				return nil, nil, err
			}
		case "trace_mode":
			mode, err := normalizeTokenTraceMode(value)
			if err != nil {
				return nil, nil, err
			}
			value = mode
		case "allowed_channel_ids":
			ids, err := normalizeTokenAllowedChannelIDs(value)
			if err != nil {
				return nil, nil, err
			}
			value = ids
		case "trace_enabled", "byok_only":
			if _, ok := value.(bool); !ok {
				return nil, nil, api.BadRequestError(fmt.Sprintf("%s must be a boolean", field), nil)
			}
		case "expired_at":
			switch number := value.(type) {
			case int, int64:
			case float64:
				if number != float64(int64(number)) {
					return nil, nil, api.BadRequestError("expired_at must be an integer", nil)
				}
				value = int64(number)
			default:
				return nil, nil, api.BadRequestError("expired_at must be an integer", nil)
			}
		}
		updates[field] = value
	}
	if roleUpdate != nil {
		updates["api_role_mode"] = roleUpdate.Mode
	}
	return updates, roleUpdate, nil
}
