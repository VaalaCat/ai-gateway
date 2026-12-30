package token

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/master/api"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func TestTokenBatchEditUpdatesSelectedTokensAndPublishesAfterCommit(t *testing.T) {
	// 1. 创建分属不同用户的三个令牌并订阅更新事件。
	h, ctx, db := setupTokenUpdateTest(t)
	tokens := seedTokenBatchEdit(t, db, consts.StatusEnabled, 1, 2, 1)
	setScope(ctx, true, 99)
	var published []uint
	_, err := events.Subscribe(ctx.GetBus(), events.TokenUpdateTopic, func(_ context.Context, token models.Token) error {
		published = append(published, token.ID)
		var committed []models.Token
		require.NoError(t, db.Where("id IN ?", []uint{tokens[0].ID, tokens[1].ID}).Find(&committed).Error)
		require.Len(t, committed, 2)
		for _, edited := range committed {
			require.Equal(t, consts.StatusDisabled, edited.Status)
			require.Equal(t, datatypes.JSONSlice[uint]{9}, edited.AllowedChannelIDs)
			if edited.ID == token.ID {
				require.Equal(t, edited, token)
			}
		}
		return nil
	})
	require.NoError(t, err)

	// 2. 重复、乱序提交前两个令牌，检查响应和发布顺序。
	response, err := h.BatchEdit(ctx, BatchEditRequest{
		IDs: []uint{tokens[1].ID, tokens[0].ID, tokens[1].ID},
		Fields: map[string]any{
			"status":              float64(consts.StatusDisabled),
			"allowed_channel_ids": []any{float64(9)},
		},
	})
	require.NoError(t, err)
	require.Equal(t, BatchEditResponse{
		UpdatedCount: 2,
		UpdatedIDs:   []uint{tokens[0].ID, tokens[1].ID},
	}, response)
	require.Equal(t, response.UpdatedIDs, published)

	// 3. 检查名称和未选中的令牌不变。
	var persisted []models.Token
	require.NoError(t, db.Order("id ASC").Find(&persisted).Error)
	require.Len(t, persisted, 3)
	require.Equal(t, tokens[0].Name, persisted[0].Name)
	require.Equal(t, tokens[1].Name, persisted[1].Name)
	require.Equal(t, tokens[2], persisted[2])
}

func TestTokenBatchEditRejectedRequestsDoNotWriteOrPublish(t *testing.T) {
	for _, tc := range []struct {
		name        string
		userIDs     []uint
		status      int
		fields      map[string]any
		wantStatus  int
		wantMessage string
	}{
		{
			name:        "普通用户不能改可用渠道",
			userIDs:     []uint{1, 1},
			status:      consts.StatusEnabled,
			fields:      map[string]any{"allowed_channel_ids": []any{}},
			wantStatus:  http.StatusBadRequest,
			wantMessage: `token field "allowed_channel_ids" is not allowed`,
		},
		{
			name:        "别人的令牌算未找到",
			userIDs:     []uint{1, 2},
			status:      consts.StatusEnabled,
			fields:      map[string]any{"status": consts.StatusDisabled},
			wantStatus:  http.StatusNotFound,
			wantMessage: "one or more tokens not found: requested 2, found 1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 1. 创建余额为负的普通用户和待修改的令牌。
			h, ctx, db := setupTokenUpdateTest(t)
			seedUserQuota(t, db, 1, -1)
			seedUserQuota(t, db, 2, 0)
			tokens := seedTokenBatchEdit(t, db, tc.status, tc.userIDs...)
			setScope(ctx, false, 1)
			var published []uint
			_, err := events.Subscribe(ctx.GetBus(), events.TokenUpdateTopic, func(_ context.Context, token models.Token) error {
				published = append(published, token.ID)
				return nil
			})
			require.NoError(t, err)

			// 2. 检查失败响应、数据库内容和更新事件。
			_, err = h.BatchEdit(ctx, BatchEditRequest{
				IDs:    []uint{tokens[0].ID, tokens[1].ID},
				Fields: tc.fields,
			})
			requireAPIStatus(t, err, tc.wantStatus)
			require.EqualError(t, err, tc.wantMessage)
			var persisted []models.Token
			require.NoError(t, db.Order("id ASC").Find(&persisted).Error)
			require.Equal(t, tokens, persisted)
			require.Empty(t, published)
		})
	}
}

func TestTokenBatchEditEnableWithDebt(t *testing.T) {
	h, ctx, db := setupTokenUpdateTest(t)
	seedUserQuota(t, db, 1, -1)
	tokens := seedTokenBatchEdit(t, db, consts.StatusDisabled, 1, 1)
	setScope(ctx, false, 1)
	_, err := h.BatchEdit(ctx, BatchEditRequest{IDs: []uint{tokens[0].ID, tokens[1].ID}, Fields: map[string]any{"status": consts.StatusEnabled}})
	require.NoError(t, err)
	for _, token := range tokens {
		var got models.Token
		require.NoError(t, db.First(&got, token.ID).Error)
		require.Equal(t, consts.StatusEnabled, got.Status)
	}
}

func TestTokenBatchEditPublishFailureLogsAndContinues(t *testing.T) {
	// 1. 创建两个令牌，让第一条事件的发布失败。
	h, ctx, db := setupTokenUpdateTest(t)
	tokens := seedTokenBatchEdit(t, db, consts.StatusEnabled, 1, 1)
	setScope(ctx, true, 1)
	logCore, logs := observer.New(zap.WarnLevel)
	ctx.Logger = zap.New(logCore)
	publishErr := errors.New("first publish failed")
	var published []uint
	_, err := events.Subscribe(ctx.GetBus(), events.TokenUpdateTopic, func(_ context.Context, token models.Token) error {
		published = append(published, token.ID)
		if token.ID == tokens[0].ID {
			return publishErr
		}
		return nil
	})
	require.NoError(t, err)

	// 2. 提交批量修改，检查写入、发布顺序和失败日志。
	response, err := h.BatchEdit(ctx, BatchEditRequest{
		IDs:    []uint{tokens[1].ID, tokens[0].ID},
		Fields: map[string]any{"status": consts.StatusDisabled},
	})
	require.NoError(t, err)
	require.Equal(t, []uint{tokens[0].ID, tokens[1].ID}, response.UpdatedIDs)
	require.Equal(t, response.UpdatedIDs, published)
	var statuses []int
	require.NoError(t, db.Model(&models.Token{}).Order("id ASC").Pluck("status", &statuses).Error)
	require.Equal(t, []int{consts.StatusDisabled, consts.StatusDisabled}, statuses)
	entries := logs.FilterMessage("publish token.update failed after commit").All()
	require.Len(t, entries, 1)
	require.EqualValues(t, tokens[0].ID, entries[0].ContextMap()["token_id"])
	require.Equal(t, publishErr.Error(), entries[0].ContextMap()["error"])
}

func TestTokenBatchEditHTTPRejectsInvalidIDsAtOriginalIndex(t *testing.T) {
	// 1. 注册批量修改 handler 和请求绑定。
	h, ctx, _ := setupTokenUpdateTest(t)
	router := gin.New()
	adapter := api.NewAdapter(nil, zap.NewNop(), ctx.App)
	router.POST("/api/tokens/batch-edit", api.Adapt(adapter, api.BindJSON, h.BatchEdit))

	// 2. 提交带重复 ID 的请求，检查非法 ID 的原始下标。
	for _, invalidID := range []string{"0", "-4", "2.5"} {
		t.Run(invalidID, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/tokens/batch-edit",
				strings.NewReader(fmt.Sprintf(`{"ids":[1,1,%s],"fields":{"status":0}}`, invalidID)))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.JSONEq(t, `{"error":"ids[2] must be a positive integer"}`, response.Body.String())
		})
	}
}

// seedTokenBatchEdit 创建批量修改测试使用的令牌并读取存储值。
func seedTokenBatchEdit(t *testing.T, db *gorm.DB, status int, userIDs ...uint) []models.Token {
	t.Helper()
	// 1. 创建名称和 key 各不相同的令牌。
	tokens := make([]models.Token, len(userIDs))
	for index, userID := range userIDs {
		tokens[index] = models.Token{
			Name:              fmt.Sprintf("token-%d", index+1),
			Key:               fmt.Sprintf("sk-batch-%d", index+1),
			UserID:            userID,
			AllowedChannelIDs: datatypes.JSONSlice[uint]{1, 2},
		}
	}
	require.NoError(t, db.Create(&tokens).Error)

	// 2. 设置令牌状态并读取数据库中的值。
	ids := make([]uint, len(tokens))
	for index, token := range tokens {
		ids[index] = token.ID
	}
	require.NoError(t, db.Model(&models.Token{}).Where("id IN ?", ids).Update("status", status).Error)
	require.NoError(t, db.Where("id IN ?", ids).Order("id ASC").Find(&tokens).Error)
	return tokens
}
