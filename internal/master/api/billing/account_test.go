package billing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master"
	"github.com/VaalaCat/ai-gateway/internal/master/api/middleware"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func billingHTTPFixture(t *testing.T) (*master.Server, string, string, uint) {
	t.Helper()
	secret := strings.Repeat("x", 32)
	srv, err := master.New(&config.MasterRuntimeConfig{Master: config.MasterConfig{Listen: ":0", DBPath: ":memory:", JWTSecret: secret}}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.Background())) })
	m := dao.NewAdminMutation(dao.NewContext(srv.App))
	user := models.User{Username: "billing_user", Role: consts.RoleUser}
	admin := models.User{Username: "billing_admin", Role: consts.RoleAdmin}
	require.NoError(t, m.User().CreateWithWallet(&user))
	require.NoError(t, m.User().CreateWithWallet(&admin))
	require.NoError(t, m.Billing().AdjustWallet(user.ID, 100))
	require.NoError(t, m.Billing().AdjustWallet(admin.ID, 2000))
	userToken, err := middleware.GenerateToken(secret, user.ID, consts.RoleUser, user.Username, "", "")
	require.NoError(t, err)
	adminToken, err := middleware.GenerateToken(secret, admin.ID, consts.RoleAdmin, admin.Username, "", "")
	require.NoError(t, err)
	return srv, userToken, adminToken, user.ID
}

func billingHTTP(t *testing.T, srv *master.Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	return w
}

func TestBillingAccountIsolation(t *testing.T) {
	srv, userToken, _, userID := billingHTTPFixture(t)
	get := func(path, token string) *httptest.ResponseRecorder {
		return billingHTTP(t, srv, http.MethodGet, path, token, nil)
	}
	require.Equal(t, 401, get("/api/billing/account", "").Code)
	require.Equal(t, 403, get("/api/admin/billing/quotas", userToken).Code)
	w := get("/api/billing/account?user_id=2", userToken)
	require.Equal(t, 200, w.Code, w.Body.String())
	var wallet models.FundingSource
	require.NoError(t, srv.DB.Where("user_id = ? AND is_wallet = 1", userID).Take(&wallet).Error)
	require.JSONEq(t, fmt.Sprintf(`{"quota":100,"used_quota":0,"wallet_funding_source_id":%d,"subscriptions":[],"history":[],"history_total":0}`, wallet.ID), w.Body.String())
	require.NotZero(t, userID)
}

func TestLogFundingFilters(t *testing.T) {
	srv, userJWT, adminJWT, userID := billingHTTPFixture(t)
	logs := srv.App.GetLogDB()
	require.NotNil(t, logs)
	require.NotSame(t, srv.DB, logs)
	otherID := userID + 100
	for _, row := range []struct {
		requestID                string
		userID, sourceID, planID uint
		name                     string
	}{
		{"a-11", userID, 11, 1, "Pro"}, {"a-12", userID, 12, 1, "Pro"},
		{"b-21", otherID, 21, 1, "Pro"}, {"wallet", userID, 10, 0, "钱包"},
		{"other-plan", userID, 13, 2, "Other"},
	} {
		require.NoError(t, logs.Create(&models.RequestLog{RequestID: row.requestID, UserID: row.userID, FundingSourceID: row.sourceID, PlanID: row.planID, FundingSourceName: row.name}).Error)
		require.NoError(t, logs.Create(&models.APIRequestLog{RequestID: row.requestID, UserID: row.userID, FundingSourceID: row.sourceID, PlanID: row.planID, FundingSourceName: row.name, APIUpstreamName: "private"}).Error)
	}
	get := func(path, token string) *httptest.ResponseRecorder {
		return billingHTTP(t, srv, http.MethodGet, path, token, nil)
	}
	type logRow struct {
		RequestID string `json:"request_id"`
		SourceID  uint   `json:"funding_source_id"`
		Name      string `json:"funding_source_name"`
		PlanID    uint   `json:"plan_id"`
	}
	list := func(t *testing.T, path, token string, total int64) []logRow {
		t.Helper()
		w := get(path, token)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body struct {
			Data  []logRow `json:"data"`
			Total int64    `json:"total"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		require.Equal(t, total, body.Total)
		return body.Data
	}
	for _, endpoint := range []string{"logs", "api-request-logs"} {
		t.Run(endpoint, func(t *testing.T) {
			adminPath, userPath := "/api/admin/"+endpoint, "/api/"+endpoint
			var rows []logRow
			for page := 1; page <= 3; page++ {
				pageRows := list(t, fmt.Sprintf("%s?plan_id=1&page_size=1&page=%d", adminPath, page), adminJWT, 3)
				require.Len(t, pageRows, 1)
				rows = append(rows, pageRows...)
			}
			require.ElementsMatch(t, []logRow{{"a-11", 11, "Pro", 1}, {"a-12", 12, "Pro", 1}, {"b-21", 21, "Pro", 1}}, rows)
			require.Len(t, list(t, fmt.Sprintf("%s?plan_id=1&user_id=%d", adminPath, userID), adminJWT, 2), 2)
			require.Equal(t, []logRow{{"a-11", 11, "Pro", 1}}, list(t, adminPath+"?funding_source_id=11", adminJWT, 1))
			require.Empty(t, list(t, adminPath+"?plan_id=2&funding_source_id=11", adminJWT, 0))
			require.Empty(t, list(t, fmt.Sprintf("%s?plan_id=1&user_id=%d&funding_source_id=21", adminPath, userID), adminJWT, 0))
			require.Empty(t, list(t, fmt.Sprintf("%s?user_id=%d&funding_source_id=21", userPath, otherID), userJWT, 0))
			require.Equal(t, []logRow{{"a-11", 11, "Pro", 1}}, list(t, userPath+"?funding_source_id=11", userJWT, 1))
			require.Len(t, list(t, userPath+"?plan_id=2", userJWT, 4), 4)
			for _, query := range []string{"funding_source_id=0", "funding_source_id=-1", "funding_source_id=abc", "funding_source_id=9223372036854775808", "funding_source_id=18446744073709551616", "plan_id=0", "plan_id=abc"} {
				require.Equal(t, http.StatusBadRequest, get(adminPath+"?"+query, adminJWT).Code, query)
			}
			if endpoint == "api-request-logs" {
				for _, path := range []struct{ prefix, token string }{{userPath, userJWT}, {adminPath, adminJWT}} {
					detail := get(path.prefix+"/a-11", path.token)
					require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
					var got logRow
					require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &got))
					require.Equal(t, logRow{"a-11", 11, "Pro", 1}, got)
					if path.prefix == userPath {
						require.NotContains(t, detail.Body.String(), "api_upstream_name")
					}
				}
				require.Equal(t, http.StatusNotFound, get(userPath+"/b-21", userJWT).Code)
			}
		})
	}
}

func TestFundingSourceOptions(t *testing.T) {
	srv, userJWT, adminJWT, userID := billingHTTPFixture(t)
	other := models.User{Username: "other_funding_user", Role: consts.RoleUser}
	require.NoError(t, srv.DB.Create(&other).Error)
	var wallet models.FundingSource
	require.NoError(t, srv.DB.Where("user_id = ? AND is_wallet = 1", userID).Take(&wallet).Error)
	oldWalletID := wallet.ID
	require.NoError(t, srv.DB.Model(&wallet).Update("id", 10).Error)
	require.NoError(t, srv.DB.Model(&models.Quota{}).Where("owner_type = ? AND owner_id = ?", corebilling.OwnerFundingSource, oldWalletID).Update("owner_id", 10).Error)
	require.NotEqualValues(t, 10, userID)
	for _, source := range []models.FundingSource{
		{ID: 11, Name: "Pro", PlanID: 1, UserID: userID},
		{ID: 12, Name: "Pro", PlanID: 1, UserID: userID, ExpiresAt: time.Now().Add(-time.Hour).Unix()},
		{ID: 21, Name: "Other user", PlanID: 1, UserID: other.ID},
	} {
		require.NoError(t, srv.DB.Create(&source).Error)
	}
	get := func(path, token string) *httptest.ResponseRecorder {
		return billingHTTP(t, srv, http.MethodGet, path, token, nil)
	}
	const userPath = "/api/billing/funding-source-options"
	const adminPath = "/api/admin/billing/funding-source-options"
	check := func(path, token, want string) {
		t.Helper()
		w := get(path, token)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.JSONEq(t, want, w.Body.String())
	}
	check(fmt.Sprintf("%s?user_id=%d&page=1&page_size=1", userPath, other.ID), userJWT,
		`{"data":[{"id":12,"name":"Pro","plan_id":1,"is_wallet":false}],"total":3,"page":1,"page_size":1}`)
	check(userPath+"?page=2&page_size=2", userJWT,
		`{"data":[{"id":10,"name":"钱包","plan_id":0,"is_wallet":true}],"total":3,"page":2,"page_size":2}`)
	check(fmt.Sprintf("%s?user_id=%d", adminPath, other.ID), adminJWT,
		`{"data":[{"id":21,"name":"Other user","plan_id":1,"is_wallet":false}],"total":1,"page":1,"page_size":20}`)
	for _, query := range []string{"", "?user_id=0", "?user_id=-1", "?user_id=abc"} {
		require.Equal(t, http.StatusBadRequest, get(adminPath+query, adminJWT).Code)
	}
	require.Equal(t, http.StatusBadRequest, get(userPath, adminJWT).Code)
	require.Equal(t, http.StatusForbidden, get(adminPath, userJWT).Code)
	require.Equal(t, http.StatusUnauthorized, get(userPath, "").Code)
	account := get("/api/billing/account", userJWT)
	require.Equal(t, http.StatusOK, account.Code, account.Body.String())
	var body struct {
		Quota    int64                  `json:"quota"`
		WalletID uint                   `json:"wallet_funding_source_id"`
		History  []models.FundingSource `json:"history"`
	}
	require.NoError(t, json.Unmarshal(account.Body.Bytes(), &body))
	require.EqualValues(t, 100, body.Quota)
	require.EqualValues(t, 10, body.WalletID)
	require.Len(t, body.History, 2)
	for _, source := range body.History {
		require.False(t, source.IsWallet)
	}
}
