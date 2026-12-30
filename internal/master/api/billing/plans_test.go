package billing_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/stretchr/testify/require"
)

func TestSetPlanPurchasableHTTP(t *testing.T) {
	srv, userToken, adminToken, userID := billingHTTPFixture(t)
	const plans = "/api/admin/billing/plans"
	quota := func(limit int) []map[string]any {
		return []map[string]any{{"metric": "calls", "limit": limit, "period": map[string]any{"kind": "lifetime"}}}
	}
	template := map[string]any{"name": "test package", "description": "before", "price": 100, "duration_days": 30, "priority": 1, "purchasable": true, "quotas": quota(10)}
	w := billingHTTP(t, srv, http.MethodPost, plans, adminToken, template)
	require.Equal(t, 201, w.Code, w.Body.String())
	var plan models.Plan
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &plan))
	w = billingHTTP(t, srv, http.MethodPost, fmt.Sprintf("/api/admin/users/%d/funding-sources", userID), adminToken, map[string]any{"plan_id": plan.ID, "operation_id": "toggle-regression"})
	require.Equal(t, 201, w.Code, w.Body.String())
	path := fmt.Sprintf("%s/%d", plans, plan.ID)
	template["description"], template["price"], template["quotas"] = "after", 200, quota(20)
	w = billingHTTP(t, srv, http.MethodPut, path, adminToken, template)
	require.Equal(t, 200, w.Code, w.Body.String())
	toggle := path + "/purchasable"
	input := map[string]any{"purchasable": false}
	require.Equal(t, 403, billingHTTP(t, srv, http.MethodPut, toggle, userToken, input).Code)
	for _, invalid := range []map[string]any{{}, {"purchasable": nil}, {"purchasable": "false"}, {"purchasable": false, "price": 100}} {
		require.Equal(t, 400, billingHTTP(t, srv, http.MethodPut, toggle, adminToken, invalid).Code)
	}
	for _, enabled := range []bool{false, true} {
		w = billingHTTP(t, srv, http.MethodPut, toggle, adminToken, map[string]any{"purchasable": enabled})
		require.Equal(t, 200, w.Code, w.Body.String())
		w = billingHTTP(t, srv, http.MethodGet, path, adminToken, nil)
		require.Equal(t, 200, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &plan))
		require.Equal(t, enabled, plan.Purchasable)
		require.EqualValues(t, 200, plan.Price)
		require.Equal(t, "after", plan.Description)
		require.EqualValues(t, 20, plan.Quotas[0].Limit)
	}
	w = billingHTTP(t, srv, http.MethodGet, "/api/billing/account", userToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"limit":10`)
}

func TestPlanPurchaseHTTP(t *testing.T) {
	srv, userToken, adminToken, userID := billingHTTPFixture(t)
	post := func(path, token string, body any) (int, string) {
		w := billingHTTP(t, srv, http.MethodPost, path, token, body)
		return w.Code, w.Body.String()
	}
	status, body := post("/api/admin/billing/plans", adminToken, map[string]any{
		"name": "Calls", "price": 25, "duration_days": 30, "purchasable": true,
		"quotas": []map[string]any{{"metric": "calls", "limit": 10, "period": map[string]any{"kind": "lifetime"}}},
	})
	require.Equal(t, 201, status, body)
	var plan models.Plan
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	path := fmt.Sprintf("/api/billing/plans/%d/purchase", plan.ID)
	status, body = post(path, userToken, map[string]any{"operation_id": "first", "expected_price": 26})
	require.Equal(t, 409, status, body)
	require.Contains(t, body, `"plan_price_changed"`)
	require.Contains(t, body, `"plan price changed"`)
	var id uint
	for range 2 {
		status, body = post(path, userToken, map[string]any{"operation_id": "first", "expected_price": 25, "user_id": 999, "grant": true})
		require.Equal(t, 201, status, body)
		var source models.FundingSource
		require.NoError(t, json.Unmarshal([]byte(body), &source))
		if id == 0 {
			id = source.ID
		}
		require.Equal(t, id, source.ID)
		require.Equal(t, userID, source.UserID)
		require.Equal(t, "purchase", source.GrantMethod)
		require.EqualValues(t, 25, source.PaidAmount)
	}
	for _, operation := range []string{"second", "third", "fourth"} {
		status, body = post(path, userToken, map[string]any{"operation_id": operation, "expected_price": 25})
		require.Equal(t, 201, status, body)
	}
	status, body = post(path, userToken, map[string]any{"operation_id": "fifth", "expected_price": 25})
	require.Equal(t, 402, status, body)
	require.Contains(t, body, `"insufficient_quota"`)
	require.Contains(t, body, `"insufficient quota"`)
	status, _ = post(fmt.Sprintf("/api/admin/users/%d/funding-sources", userID), userToken, map[string]any{"operation_id": "grant", "plan_id": plan.ID})
	require.Equal(t, 403, status)
}

func TestFundingExpiryUpdateKeepsUsageAndEndedRules(t *testing.T) {
	srv, userToken, adminToken, userID := billingHTTPFixture(t)
	ctx := dao.NewContext(srv.App)
	w := billingHTTP(t, srv, http.MethodPost, "/api/admin/billing/plans", adminToken, map[string]any{
		"name": "Cycle", "price": 25, "duration_days": 30, "purchasable": false,
		"quotas": []map[string]any{
			{"metric": "calls", "limit": 10, "period": map[string]any{"kind": "interval", "duration_seconds": 18000}},
			{"metric": "tokens", "limit": 10, "period": map[string]any{"kind": "daily", "timezone": "Asia/Shanghai", "anchor": "2026-01-01T00:00:00+08:00"}},
		},
	})
	require.Equal(t, 201, w.Code, w.Body.String())
	var plan models.Plan
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &plan))
	w = billingHTTP(t, srv, http.MethodPost, fmt.Sprintf("/api/admin/users/%d/funding-sources", userID), adminToken, map[string]any{"plan_id": plan.ID, "operation_id": "gift"})
	require.Equal(t, 201, w.Code, w.Body.String())
	var source models.FundingSource
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &source))
	q := dao.NewAdminQuery(ctx).Billing()
	sources, err := q.ListFundingSources(userID, time.Now())
	require.NoError(t, err)
	var liveID, endedID uint
	var start int64
	for _, s := range sources {
		if s.ID == source.ID {
			for _, quota := range s.Quotas {
				if quota.Metric == "calls" {
					liveID = quota.ID
					start = quota.Period.StartAt(time.Now())
				} else {
					endedID = quota.ID
				}
			}
		}
	}
	require.NotZero(t, liveID)
	require.NotZero(t, endedID)
	w = billingHTTP(t, srv, http.MethodGet, "/api/billing/account", userToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"timezone":"Asia/Shanghai"`)
	w = billingHTTP(t, srv, http.MethodPut, fmt.Sprintf("/api/admin/billing/quotas/%d/usage", liveID), adminToken, map[string]any{"period_start": start, "used": 2})
	require.Equal(t, 200, w.Code, w.Body.String())
	w = billingHTTP(t, srv, http.MethodDelete, fmt.Sprintf("/api/admin/billing/quotas/%d", endedID), adminToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	ended, err := q.GetQuotaRecord(endedID)
	require.NoError(t, err)
	path := fmt.Sprintf("/api/admin/billing/funding-sources/%d", source.ID)
	w = billingHTTP(t, srv, http.MethodPut, path, adminToken, map[string]any{"priority": 90})
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), fmt.Sprintf(`"expires_at":%d`, source.ExpiresAt))
	w = billingHTTP(t, srv, http.MethodPut, path, adminToken, map[string]any{"expires_at": 0})
	require.Equal(t, 200, w.Code, w.Body.String())
	got, err := q.GetQuotaRecord(endedID)
	require.NoError(t, err)
	require.Equal(t, ended.ExpiresAt, got.ExpiresAt)
	w = billingHTTP(t, srv, http.MethodGet, "/api/billing/account?page=2", userToken, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"grant_method":"grant"`)
	require.Contains(t, w.Body.String(), `"expires_at":0`)
	require.Contains(t, w.Body.String(), `"duration_seconds":18000`)
	require.Contains(t, w.Body.String(), `"used":2`)
	require.Contains(t, w.Body.String(), `"history":[]`)
}
