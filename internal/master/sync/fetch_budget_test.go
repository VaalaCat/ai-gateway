package sync_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/VaalaCat/ai-gateway/internal/pkg/ws"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestBudgetFetchSharedOwners(t *testing.T) {
	srv := setupMaster(t)
	agent := models.Agent{AgentID: "budget-agent", Secret: "test-secret", Status: 1}
	require.NoError(t, srv.DB.Create(&agent).Error)
	quota := models.Quota{OwnerType: billing.OwnerGroup, OwnerID: 1, Metric: billing.MetricCalls, Limit: 10, PeriodKind: billing.PeriodLifetime}
	require.NoError(t, srv.DB.Create(&quota).Error)
	require.NoError(t, srv.DB.Create(&models.QuotaUsage{QuotaID: quota.ID, Metric: quota.Metric, Used: 3}).Error)
	server := httptest.NewServer(srv.Router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	headers := http.Header{}
	headers.Set(consts.HeaderXAgentID, agent.AgentID)
	headers.Set(consts.HeaderXAgentSecret, agent.Secret)
	client, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/agent", zap.NewNop(), headers)
	require.NoError(t, err)
	defer client.Close()

	group := billing.QuotaOwner{OwnerType: billing.OwnerGroup, OwnerID: 1}
	channel := billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: 1}
	raw, err := client.Call(ctx, consts.RPCSyncFetchBudget, protocol.FetchBudgetRequest{Owners: []billing.QuotaOwner{group, channel, group, channel}})
	require.NoError(t, err)
	var got protocol.BudgetData
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, []billing.QuotaOwner{group, channel}, got.Owners)
	require.Len(t, got.Limits, 1)
	require.Equal(t, quota.ID, got.Limits[0].ID)
	require.Equal(t, []billing.QuotaUsage{{QuotaID: quota.ID, Metric: quota.Metric, Used: 3}}, got.Usages)
	require.Empty(t, got.Sources)
	require.Empty(t, got.Unavailable)

	raw, err = client.Call(ctx, consts.RPCSyncFullSync, protocol.FullSyncRequest{Entity: "user_group", PageSize: 1})
	require.NoError(t, err)
	var page protocol.FullSyncResponse
	require.NoError(t, json.Unmarshal(raw, &page))
	require.NotNil(t, page.Budget)
	require.Equal(t, []billing.QuotaOwner{group}, page.Budget.Owners)
	require.Equal(t, got.Usages, page.Budget.Usages)
	_, err = client.Call(ctx, consts.RPCSyncFetchBudget, protocol.FetchBudgetRequest{
		Owners: []billing.QuotaOwner{{OwnerType: billing.OwnerFundingSource, OwnerID: 1}},
	})
	require.Error(t, err)
}
