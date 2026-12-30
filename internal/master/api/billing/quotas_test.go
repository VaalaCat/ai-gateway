package billing_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/stretchr/testify/require"
)

func TestCreateFundingSourceQuotaHTTP(t *testing.T) {
	srv, userToken, adminToken, userID := billingHTTPFixture(t)
	now := time.Now().Unix()
	source := models.FundingSource{UserID: userID, Name: "existing", StartsAt: now - 60, ExpiresAt: now + 3600}
	require.NoError(t, srv.DB.Create(&source).Error)
	path := "/api/admin/billing/quotas"
	body := map[string]any{"owner_type": "funding_source", "owner_id": source.ID, "metric": "calls", "limit": 10, "period": map[string]any{"kind": "interval", "duration_seconds": 18000}}
	require.Equal(t, 403, billingHTTP(t, srv, http.MethodPost, path, userToken, body).Code)
	w := billingHTTP(t, srv, http.MethodPost, path, adminToken, body)
	require.Equal(t, 201, w.Code, w.Body.String())
	var rule models.Quota
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rule))
	require.GreaterOrEqual(t, rule.StartsAt, now)
	require.Equal(t, source.ExpiresAt, rule.ExpiresAt)
	require.Equal(t, rule.StartsAt, rule.PeriodAnchor)
	require.Contains(t, w.Body.String(), `"ended":false`)
	account := billingHTTP(t, srv, http.MethodGet, "/api/billing/account", userToken, nil)
	require.Contains(t, account.Body.String(), `"limit":10`)
	item := fmt.Sprintf("%s/%d", path, rule.ID)
	require.Equal(t, 200, billingHTTP(t, srv, http.MethodDelete, item, adminToken, nil).Code)
	require.Contains(t, billingHTTP(t, srv, http.MethodGet, item, adminToken, nil).Body.String(), `"ended":true`)
	var wallet models.FundingSource
	require.NoError(t, srv.DB.Where("user_id = ? AND is_wallet = 1", userID).First(&wallet).Error)
	body["owner_id"] = wallet.ID
	require.Equal(t, 400, billingHTTP(t, srv, http.MethodPost, path, adminToken, body).Code)
	require.NoError(t, srv.DB.Model(&source).UpdateColumn("expires_at", now-1).Error)
	body["owner_id"] = source.ID
	require.Equal(t, 400, billingHTTP(t, srv, http.MethodPost, path, adminToken, body).Code)
}

func TestBillingQuotaUsageHTTP(t *testing.T) {
	srv, userToken, adminToken, userID := billingHTTPFixture(t)
	const target = "/api/admin/billing/quotas"
	w := billingHTTP(t, srv, http.MethodPost, target, adminToken, map[string]any{"owner_type": "user", "owner_id": userID, "metric": "calls", "limit": 10, "period": map[string]any{"kind": "lifetime"}})
	require.Equal(t, 201, w.Code, w.Body.String())
	var quota models.Quota
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &quota))
	require.NotZero(t, quota.ID)
	path := fmt.Sprintf("%s/%d", target, quota.ID)
	w = billingHTTP(t, srv, http.MethodPut, path+"/usage", userToken, map[string]any{"period_start": 0, "used": 2})
	require.Equal(t, 403, w.Code, w.Body.String())
	w = billingHTTP(t, srv, http.MethodPut, path+"/usage", adminToken, map[string]any{"period_start": 1, "used": 2})
	require.Equal(t, 400, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"invalid_quota"`)
	w = billingHTTP(t, srv, http.MethodPut, path+"/usage", adminToken, map[string]any{"period_start": 0, "used": 2, "metric": "tokens"})
	require.Equal(t, 200, w.Code, w.Body.String())
	w = billingHTTP(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/billing/quota-usages?owner_type=user&owner_id=%d&period_start=0&metric=calls", userID), adminToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"used":2`)
	w = billingHTTP(t, srv, http.MethodGet, fmt.Sprintf("%s?ids=%d,99999", target, quota.ID), adminToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"total":1`)
	w = billingHTTP(t, srv, http.MethodDelete, path, adminToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
}
