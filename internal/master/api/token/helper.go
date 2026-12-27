package token

import (
	"encoding/json"

	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/utils"
	"gorm.io/datatypes"
)

// validateTokenOwnerBalance 读取令牌所属用户并检查是否欠费。
func validateTokenOwnerBalance(users dao.AdminUserQuery, userID uint) error {
	// 1. 读取余额并拒绝负余额。
	user, err := users.GetByID(userID)
	if err != nil {
		return api.InternalError("load token owner failed", err)
	}
	if user.Quota < 0 {
		return api.BadRequestError("insufficient balance, cannot enable token", nil)
	}
	return nil
}

// normalizeTokenTraceMode 校验并转换令牌追踪模式。
func normalizeTokenTraceMode(raw any) (models.TokenTraceMode, error) {
	// 1. 校验追踪模式的类型和值。
	value, ok := raw.(string)
	if !ok {
		return "", api.BadRequestError("trace_mode must be a string", nil)
	}
	mode, err := models.NormalizeTokenTraceModeForWrite(value)
	if err != nil {
		return "", api.BadRequestError(err.Error(), err)
	}
	return mode, nil
}

// validateTokenModels 检查令牌模型白名单的 JSON 和模型匹配规则。
func validateTokenModels(raw any) error {
	// 1. 将白名单解析为模型规则列表，再逐条校验。
	modelsJSON, ok := raw.(string)
	if !ok {
		return api.BadRequestError("models must be a JSON array string", nil)
	}
	if modelsJSON == "" {
		return nil
	}
	var patterns []string
	if err := json.Unmarshal([]byte(modelsJSON), &patterns); err != nil {
		return api.BadRequestError("invalid models JSON: must be a JSON array of strings", err)
	}
	if err := utils.ValidateModelPatterns(patterns); err != nil {
		return api.BadRequestError("invalid model pattern: "+err.Error(), err)
	}
	return nil
}

// normalizeTokenAllowedChannelIDs 校验可用渠道并转换成数据库字段类型。
func normalizeTokenAllowedChannelIDs(raw any) (datatypes.JSONSlice[uint], error) {
	// 1. 解析并校验渠道 ID 列表。
	ids, err := api.NormalizeAllowedChannelIDs(raw)
	if err != nil {
		return nil, api.BadRequestError(err.Error(), err)
	}
	if err := validateAllowedChannelIDsForToken(ids); err != nil {
		return nil, api.BadRequestError(err.Error(), err)
	}
	return datatypes.JSONSlice[uint](ids), nil
}
