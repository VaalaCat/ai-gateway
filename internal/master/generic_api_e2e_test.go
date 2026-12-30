package master

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentcache "github.com/VaalaCat/ai-gateway/internal/agent/cache"
	"github.com/VaalaCat/ai-gateway/internal/agent/genericapi"
	"github.com/VaalaCat/ai-gateway/internal/agent/reporter"
	agenttunnel "github.com/VaalaCat/ai-gateway/internal/agent/tunnel"
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	masterapiusage "github.com/VaalaCat/ai-gateway/internal/master/apiusage"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/agentproxy"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	wire "github.com/VaalaCat/ai-gateway/internal/pkg/tunnel"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	genericAPIE2ERequestBody     = "generic-api-e2e-body"
	genericAPIE2ERequestBodyHash = "634be56fe2e6af23bef003523f10014cb0aa449ce9bb2ea34f8bc4114c67e5ed"
)

type genericAPIE2EHarness struct{}

func newGenericAPIE2EHarness(t *testing.T) *genericAPIE2EHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	return &genericAPIE2EHarness{}
}

// Production break caught: selecting local, Direct, or Relay twice must never
// replay a body or create a second provider dispatch.
func TestGenericAPIE2ELocalDirectRelayMatrixSingleDispatch(t *testing.T) {
	harness := newGenericAPIE2EHarness(t)
	harness.assertLocalDirectRelayMatrix(t)
}

type genericAPIChangeLimiter func()

func (l genericAPIChangeLimiter) Acquire(context.Context, genericapi.APIRequestFacts) (genericapi.APIPermit, error) {
	l()
	return nil, nil
}

type genericAPIControlClient struct {
	call func(context.Context, string, any) (json.RawMessage, error)
}

func (c *genericAPIControlClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.call(ctx, method, params)
}
func (*genericAPIControlClient) OnNotification(string, app.NotificationHandler) {}
func (*genericAPIControlClient) Notify(string, any) error                       { return nil }
func (*genericAPIControlClient) ReadLoop()                                      {}
func (*genericAPIControlClient) Close() error                                   { return nil }

func TestGenericAPIOfflineAuthorization(t *testing.T) {
	var dispatches atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatches.Add(1)
		if websocket.IsWebSocketUpgrade(r) {
			upgrader := websocket.Upgrader{}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err == nil {
				_ = conn.WriteMessage(websocket.TextMessage, []byte("offline"))
				_ = conn.Close()
			}
			return
		}
		_, _ = io.WriteString(w, "offline")
	}))
	t.Cleanup(provider.Close)
	var controlCalls atomic.Int32
	var budgetCalls atomic.Int32
	control := &genericAPIControlClient{call: func(_ context.Context, method string, params any) (json.RawMessage, error) {
		if method == consts.RPCSyncFetchBudget {
			budgetCalls.Add(1)
			owners := params.(protocol.FetchBudgetRequest).Owners
			return json.Marshal(protocol.BudgetData{Owners: owners, Sources: []billing.FundingSource{{UserID: 7, IsWallet: true, Quotas: []billing.Quota{{QuotaSpec: billing.QuotaSpec{Metric: billing.MetricBilledCost, Limit: 100000, Period: billing.Period{Kind: billing.PeriodLifetime}}}}}}})
		}
		controlCalls.Add(1)
		return nil, errors.New("unexpected control RPC")
	}}
	store := agentcache.NewStore(control, config.AgentCacheConfig{})
	t.Cleanup(store.Close)
	logger := zap.NewNop()
	bus := eventbus.NewMemoryBus()
	t.Cleanup(func() { _ = bus.Close() })
	syncer := agentcache.NewSyncer(store, control, bus, logger, time.Hour)
	session := syncer.CurrentControlSession()
	var uploadAllowed atomic.Bool
	uploadAllowed.Store(true)
	uploaded := make(chan protocol.APIUsageEntry, 32)
	masterUsage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		input, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer input.Close()
		var report protocol.UsageReport
		if err := json.NewDecoder(input).Decode(&report); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		for _, entry := range report.APIRequests {
			uploaded <- entry
		}
		_ = json.NewEncoder(w).Encode(map[string]int{"accepted_logs": len(report.Logs), "accepted_api_requests": len(report.APIRequests)})
	}))
	t.Cleanup(masterUsage.Close)
	stream, err := reporter.OpenUsageStream(t.TempDir(), logger)
	require.NoError(t, err)
	uploader, err := reporter.NewUsageUploader(reporter.UploaderConfig{
		Stream: stream, MasterURL: masterUsage.URL, AgentID: "offline-test", Secret: "test-secret", Logger: logger,
		SupportsGenericAPIUsage: uploadAllowed.Load,
	})
	require.NoError(t, err)
	usageReporter := reporter.New(bus, logger, stream, uploader)
	require.NoError(t, usageReporter.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, usageReporter.Close(context.Background())) })
	fixture := genericAPIE2ERoute(provider.URL)
	fixture.route.Protocols = append(fixture.route.Protocols, genericapi.ProtocolWebSocket)
	fixture.route.AllowedMethods = append(fixture.route.AllowedMethods, http.MethodGet)
	index := store.APIIndex
	require.NoError(t, index.ReplaceServices([]protocol.SyncedAPIService{fixture.service}))
	require.NoError(t, index.ReplaceRoutes([]protocol.SyncedAPIRoute{fixture.route}))
	require.NoError(t, index.ReplaceUpstreams([]protocol.SyncedAPIUpstream{fixture.upstream}))
	require.NoError(t, index.ReplaceRoles([]protocol.SyncedAPIRole{{ID: 1, Permissions: []protocol.APIPermissionGrant{
		{Resource: string(models.APIResourceService), ResourceID: fixture.service.ID, Action: string(models.APIPermissionInvoke)},
	}}}))
	require.NoError(t, index.ReplaceUserGroupRoleSets(nil))
	store.SetUser(&protocol.SyncedUser{ID: 7, GroupID: 1})
	store.SetUserAPIRoleSet(7, &protocol.APIRoleSet{RoleIDs: []uint{1}})
	for _, token := range []models.Token{
		{ID: 8, Key: "inherit", UserID: 7, Status: 1, APIRoleMode: models.APIRoleModeInherit},
		{ID: 9, Key: "explicit", UserID: 7, Status: 1, APIRoleMode: models.APIRoleModeExplicit},
		{ID: 10, Key: "denied", UserID: 7, Status: 1, APIRoleMode: models.APIRoleModeExplicit},
		{ID: 11, Key: "expired", UserID: 7, Status: 1, ExpiredAt: 1},
		{ID: 12, Key: "missing-roles", UserID: 7, Status: 1, APIRoleMode: models.APIRoleModeExplicit},
		{ID: 13, Key: "missing-user", UserID: 99, Status: 1, APIRoleMode: models.APIRoleModeExplicit},
	} {
		store.SetToken(&token)
	}
	store.SetTokenAPIRoleSet(9, &protocol.APIRoleSet{RoleIDs: []uint{1}})
	store.SetTokenAPIRoleSet(10, &protocol.APIRoleSet{RoleIDs: []uint{}})
	store.SetTokenAPIRoleSet(13, &protocol.APIRoleSet{RoleIDs: []uint{1}})
	var changeBeforeDispatch atomic.Bool
	upstreamLimiter := genericAPIChangeLimiter(func() {
		if changeBeforeDispatch.Swap(false) {
			_ = index.ApplyRole(events.ActionDelete, protocol.SyncedAPIRole{ID: 1})
		}
	})
	picker := genericapi.NewAPIUpstreamPicker(index, genericAPIE2EBreakerFinder{})
	router := gin.New()
	group := router.Group("/v1")
	genericapi.RegisterRoutes(group, genericapi.NewHandler(genericapi.HandlerOptions{
		AuthStore: store,
		Finder:    genericapi.NewServiceFinder(index), Permission: genericapi.NewPermissionGate(store, store, index),
		Quota: genericapi.NewQuotaGate(store, store),
		Usage: genericapi.NewUsageBuilder(nil), Reporter: usageReporter, MasterUsageSupport: genericAPIE2EMasterUsageSupport{}, SourceAgentID: "offline-test",
		Handlers: map[string]genericapi.ProtocolHandler{
			genericapi.ProtocolHTTP:      genericapi.NewHTTPHandler(picker, genericapi.NewHTTPTransport(""), upstreamLimiter),
			genericapi.ProtocolWebSocket: genericapi.NewWebSocketHandler(genericapi.WebSocketHandlerOptions{Picker: picker, Limiter: upstreamLimiter}),
		},
	}))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	url := server.URL + "/v1/api/weather/current"
	request := func(key string, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, resp.StatusCode, string(body))
		return resp.Header.Get(consts.HeaderXRequestID)
	}
	request("inherit", 200)
	require.EqualValues(t, 1, budgetCalls.Load(), "冷请求一次批查")
	request("explicit", 200)
	require.EqualValues(t, 2, budgetCalls.Load(), "只补查第二个令牌")
	require.Eventually(t, func() bool { return len(uploaded) == 2 }, 3*time.Second, time.Millisecond)
	<-uploaded
	<-uploaded
	uploadAllowed.Store(false)
	require.True(t, syncer.EndControlSession(session))
	offlineInherit := request("inherit", 200)
	offlineExplicit := request("explicit", 200)
	request("denied", 403)
	request("expired", 403)
	request("missing-roles", 503)
	conn, response, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(url, "http"), http.Header{"Authorization": {"Bearer inherit"}})
	require.NoError(t, err)
	require.Equal(t, 101, response.StatusCode)
	offlineWebSocket := response.Header.Get(consts.HeaderXRequestID)
	_, message, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "offline", string(message))
	_ = conn.Close()
	require.EqualValues(t, 5, dispatches.Load())
	require.Zero(t, controlCalls.Load(), "断连保留的权限不回源")
	require.EqualValues(t, 2, budgetCalls.Load(), "断连的 HTTP/WS 请求不补查预算")
	request("unknown", 401)
	require.EqualValues(t, 1, controlCalls.Load(), "仅未知 Token 需要走既有回源")
	request("missing-user", 503)
	require.EqualValues(t, 2, controlCalls.Load(), "缺失用户时只尝试一次既有查询")
	require.EqualValues(t, 5, dispatches.Load())
	require.Empty(t, uploaded)
	require.Eventually(t, func() bool { count, err := stream.PendingCount(t.Context()); return err == nil && count >= 3 }, time.Second, time.Millisecond)
	require.NotNil(t, syncer.BeginControlSession(control))
	uploadAllowed.Store(true)
	pendingIDs := map[string]bool{offlineInherit: true, offlineExplicit: true, offlineWebSocket: true}
	require.Len(t, pendingIDs, 3)
	deadline := time.After(9 * time.Second)
	for len(pendingIDs) != 0 {
		select {
		case entry := <-uploaded:
			if pendingIDs[entry.RequestID] {
				require.True(t, entry.StatusCode == 200 || entry.StatusCode == 101)
				delete(pendingIDs, entry.RequestID)
			}
		case <-deadline:
			t.Fatalf("离线用量未送达: %v", pendingIDs)
		}
	}
	changeBeforeDispatch.Store(true)
	request("inherit", 403)
	require.EqualValues(t, 5, dispatches.Load())
	require.NoError(t, index.ApplyRole(events.ActionCreate, protocol.SyncedAPIRole{ID: 1, Permissions: []protocol.APIPermissionGrant{
		{Resource: string(models.APIResourceService), ResourceID: fixture.service.ID, Action: string(models.APIPermissionInvoke)},
	}}))
	changeBeforeDispatch.Store(true)
	_, deniedUpgrade, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(url, "http"), http.Header{"Authorization": {"Bearer inherit"}})
	require.Error(t, err)
	require.NotNil(t, deniedUpgrade)
	defer deniedUpgrade.Body.Close()
	require.Equal(t, 403, deniedUpgrade.StatusCode)
	require.EqualValues(t, 5, dispatches.Load())
	index.MarkDirty(events.EntityAPIRole)
	request("inherit", 503)
	require.EqualValues(t, 5, dispatches.Load())
	t.Log("在线 HTTP 200/200；离线 HTTP 200/200、WebSocket 101；拒绝 403/403/401/503 未派发；恢复后收到 3 个原请求 ID，累计上游调用 5 次")
}

func TestAPIReconnectRoleModeChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var dispatches atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dispatches.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(provider.Close)
	fixture := genericAPIE2ERoute(provider.URL)
	role := protocol.SyncedAPIRole{ID: 1, Permissions: []protocol.APIPermissionGrant{
		{Resource: string(models.APIResourceService), ResourceID: fixture.service.ID, Action: string(models.APIPermissionInvoke)},
	}}
	old := &genericAPIControlClient{call: func(context.Context, string, any) (json.RawMessage, error) {
		return nil, errors.New("old control connection closed")
	}}
	store := agentcache.NewStore(old, config.AgentCacheConfig{})
	t.Cleanup(store.Close)
	syncer := agentcache.NewSyncer(store, old, nil, zap.NewNop(), time.Hour)
	oldSession := syncer.CurrentControlSession()
	index := store.APIIndex
	require.NoError(t, index.ReplaceServices([]protocol.SyncedAPIService{fixture.service}))
	require.NoError(t, index.ReplaceRoutes([]protocol.SyncedAPIRoute{fixture.route}))
	require.NoError(t, index.ReplaceUpstreams([]protocol.SyncedAPIUpstream{fixture.upstream}))
	require.NoError(t, index.ReplaceRoles([]protocol.SyncedAPIRole{role}))
	require.NoError(t, index.ReplaceUserGroupRoleSets(nil))
	user := protocol.SyncedUser{ID: 7, GroupID: 1}
	token := models.Token{ID: 8, Key: "switch-mode", UserID: user.ID, Status: 1, APIRoleMode: models.APIRoleModeInherit}
	store.SetUser(&user)
	store.SetToken(&token)
	store.SetUserAPIRoleSet(user.ID, &protocol.APIRoleSet{RoleIDs: []uint{role.ID}})
	upstreams := genericapi.NewAPIUpstreamPicker(index, genericAPIE2EBreakerFinder{})
	router := gin.New()
	genericapi.RegisterRoutes(router.Group("/v1"), genericapi.NewHandler(genericapi.HandlerOptions{
		AuthStore: store, Finder: genericapi.NewServiceFinder(index), Permission: genericapi.NewPermissionGate(store, store, index),
		Quota: genericapi.NewQuotaGate(store, store), Handlers: map[string]genericapi.ProtocolHandler{
			genericapi.ProtocolHTTP: genericapi.NewHTTPHandler(upstreams, genericapi.NewHTTPTransport("")),
		},
	}))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	request := func(want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/api/weather/current", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token.Key)
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, resp.StatusCode, string(body))
	}
	request(200)
	require.True(t, syncer.EndControlSession(oldSession))
	request(200)
	changeToken, changeUser := token, user
	changeToken.APIRoleMode = models.APIRoleModeExplicit
	changeUser.GroupID = 2
	lastPage, finishSync := make(chan struct{}), make(chan struct{})
	var onDemand atomic.Int32
	newClient := &genericAPIControlClient{call: func(callCtx context.Context, method string, input any) (json.RawMessage, error) {
		switch method {
		case consts.RPCSyncFullSync:
			req := input.(protocol.FullSyncRequest)
			resp := protocol.FullSyncResponse{Items: json.RawMessage(`[]`), Version: 7, BaseVersion: 7, Keyset: true}
			var items any
			switch req.Entity {
			case events.EntityAgent:
				resp.SnapshotContract = protocol.AgentFullSyncSnapshotContractV1
			case events.EntityAPIService:
				items, resp.LastID = []protocol.SyncedAPIService{fixture.service}, fixture.service.ID
			case events.EntityAPIRoute:
				items, resp.LastID = []protocol.SyncedAPIRoute{fixture.route}, fixture.route.ID
			case events.EntityAPIUpstream:
				items, resp.LastID = []protocol.SyncedAPIUpstream{fixture.upstream}, fixture.upstream.ID
			case events.EntityAPIRole:
				items, resp.LastID = []protocol.SyncedAPIRole{role}, role.ID
			case events.EntityUserGroupAPIRoleSet:
				resp.SnapshotContract = protocol.APIFullSyncSnapshotContractV1
			}
			if items != nil {
				var err error
				resp.Items, err = json.Marshal(items)
				if err != nil {
					return nil, err
				}
				resp.SnapshotMaxID = resp.LastID
				resp.SnapshotContract = protocol.APIFullSyncSnapshotContractV1
			}
			return json.Marshal(resp)
		case consts.RPCSyncFetchUserAPIRoles:
			return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: user.ID, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{role.ID}}})
		case consts.RPCSyncFetchTokenAPIRoles:
			onDemand.Add(1)
			return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: token.ID, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{}}})
		case consts.RPCSyncFetchEntity:
			req := input.(protocol.FetchEntityRequest)
			var fact any = changeUser
			if req.Entity == events.EntityToken {
				// 已发布旧数据的请求不能读取尚未返回的新令牌模式。
				close(lastPage)
				select {
				case <-finishSync:
				case <-callCtx.Done():
					return nil, callCtx.Err()
				}
				fact = changeToken
			}
			data, err := json.Marshal(fact)
			if err != nil {
				return nil, err
			}
			return json.Marshal(protocol.FetchEntityResponse{Found: true, Data: data})
		default:
			return nil, errors.New("unexpected RPC")
		}
	}}
	newSession := syncer.BeginControlSession(newClient)
	done := make(chan error, 1)
	go func() { done <- syncer.FullSyncForSession(ctx, newSession) }()
	select {
	case <-lastPage:
	case <-ctx.Done():
		t.Fatal("重连未开始核验令牌")
	}
	request(200)
	require.Zero(t, onDemand.Load())
	close(finishSync)
	require.NoError(t, <-done)
	request(403)
	// 旧会话的允许模式推送晚到，不能恢复继承权限。
	data, err := json.Marshal(token)
	require.NoError(t, err)
	applied, err := syncer.ApplySyncPushForSession(oldSession, protocol.SyncPushParams{
		Entity: events.EntityToken, Action: events.ActionUpdate, Data: data, Version: 999,
	})
	require.NoError(t, err)
	require.False(t, applied)
	request(403)
	require.EqualValues(t, 1, onDemand.Load())
	require.EqualValues(t, 3, dispatches.Load())
	require.True(t, syncer.ResetAPIPermissionsForSession(newSession))
	require.False(t, index.AllReady(), "换登记身份不能沿用前一份配置")
	t.Log("在线、断连及重连核验中 HTTP 200；切换显式无权后 403，旧会话推送后仍 403；累计派发 3 次")
}

// Production breaks caught: request/response trailers must survive both
// tunnel paths, and a provider response must cancel an unfinished upload.
func TestGenericAPIE2ERequestResponseTrailerAndEarlyResponse(t *testing.T) {
	harness := newGenericAPIE2EHarness(t)
	for _, path := range []app.RoutePath{app.RoutePathLocal, app.RoutePathDirect, app.RoutePathRelay} {
		path := path
		t.Run(string(path)+"_trailers", func(t *testing.T) {
			harness.assertHTTPBidirectionalTrailers(t, path)
		})
		t.Run(string(path)+"_early_response", func(t *testing.T) {
			harness.assertHTTPEarlyResponse(t, path)
		})
	}
}

// Production breaks caught: every pre-dispatch gate must retain its public
// status, while successful usage is charged at the service price read later by
// the Master settler rather than a stale source-side snapshot.
func TestGenericAPIE2ERBACQuotaLimiterAndSettlement(t *testing.T) {
	harness := newGenericAPIE2EHarness(t)
	tests := []struct {
		name          string
		gates         genericAPIE2EGates
		wantStatus    int
		wantCode      string
		wantDispatch  bool
		settleCurrent bool
	}{
		{name: "rbac forbidden", gates: genericAPIE2EGates{permissionErr: genericapi.ErrAPIForbidden}, wantStatus: http.StatusForbidden, wantCode: genericapi.CodeAPIForbidden},
		{name: "quota exhausted", gates: genericAPIE2EGates{quotaErr: genericapi.ErrInsufficientQuota}, wantStatus: http.StatusPaymentRequired, wantCode: genericapi.CodeInsufficientQuota},
		{name: "limiter rejected", gates: genericAPIE2EGates{limiterErr: genericapi.ErrAPIRateLimited}, wantStatus: http.StatusTooManyRequests, wantCode: genericapi.CodeRateLimited},
		{name: "settled success", wantStatus: http.StatusOK, wantDispatch: true, settleCurrent: true},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var providerCalls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				providerCalls.Add(1)
				_, err := io.Copy(io.Discard, request.Body)
				require.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(provider.Close)
			router, reporter, _ := harness.httpRouterWithGates(t, app.RoutePathLocal, provider.URL, test.gates)
			request := httptest.NewRequest(http.MethodPost, "/v1/api/weather/current", bytes.NewBufferString("billing-body"))
			response := httptest.NewRecorder()

			router.ServeHTTP(response, request)

			require.Equal(t, test.wantStatus, response.Code)
			require.Equal(t, test.wantDispatch, providerCalls.Load() == 1)
			if test.wantCode != "" {
				require.Contains(t, response.Body.String(), `"code":"`+test.wantCode+`"`)
			}
			entries := reporter.Entries()
			require.Len(t, entries, 1)
			require.Equal(t, test.wantDispatch, entries[0].ProviderDispatched)
			if test.settleCurrent {
				finder := &genericAPIE2ECurrentServiceFinder{service: models.APIService{ID: 7, PricePerCall: 100}}
				finder.service.PricePerCall = 12345
				settlement, err := masterapiusage.NewAPIUsageSettler(finder).Settle(t.Context(), entries[0])
				require.NoError(t, err)
				require.Equal(t, int64(12345), settlement.Quota)
			}
		})
	}
}

func TestGenericAPIRootRouteE2EForwardsDynamicFirstSegment(t *testing.T) {
	providerPath := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		providerPath <- request.URL.RequestURI()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(provider.Close)

	fixture := genericAPIE2ERoute(provider.URL)
	fixture.route.Slug = ""
	fixture.route.ForwardSubpath = true
	index := agentcache.NewAPIIndex()
	require.NoError(t, index.ReplaceServices([]protocol.SyncedAPIService{fixture.service}))
	require.NoError(t, index.ReplaceRoutes([]protocol.SyncedAPIRoute{fixture.route}))
	require.NoError(t, index.ReplaceUpstreams([]protocol.SyncedAPIUpstream{fixture.upstream}))
	require.NoError(t, index.ReplaceRoles(nil))
	require.NoError(t, index.ReplaceUserGroupRoleSets(nil))

	upstreams := genericapi.NewAPIUpstreamPicker(index, genericAPIE2EBreakerFinder{})
	handler := genericapi.NewHandler(genericapi.HandlerOptions{
		Finder:     genericapi.NewServiceFinder(index),
		Permission: genericAPIE2EPermissionGate{}, Quota: genericAPIE2EQuotaGate{},
		Handlers: map[string]genericapi.ProtocolHandler{
			genericapi.ProtocolHTTP: genericapi.NewHTTPHandler(upstreams, genericapi.NewHTTPTransport("")),
		},
	})
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/api/weather/acme/users?active=true", nil)

	genericAPIE2ERouter(handler).ServeHTTP(response, request)

	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, "/provider/acme/users?active=true", <-providerPath)
}

func (h *genericAPIE2EHarness) assertLocalDirectRelayMatrix(t *testing.T) {
	t.Helper()
	for _, path := range []app.RoutePath{app.RoutePathLocal, app.RoutePathDirect, app.RoutePathRelay} {
		path := path
		t.Run(string(path), func(t *testing.T) {
			var providerCalls atomic.Int32
			providerHashes := make(chan string, 1)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				providerCalls.Add(1)
				body, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				sum := sha256.Sum256(body)
				providerHashes <- hex.EncodeToString(sum[:])
				w.WriteHeader(http.StatusCreated)
				_, err = io.WriteString(w, "provider-response")
				require.NoError(t, err)
			}))
			t.Cleanup(provider.Close)
			router, reporter, tunnelOpens := h.httpRouterForPath(t, path, provider.URL)
			request := httptest.NewRequest(http.MethodPost, "/v1/api/weather/current", bytes.NewBufferString(genericAPIE2ERequestBody))
			request.Header.Set(consts.HeaderXRequestID, "generic-api-e2e-"+string(path))
			response := httptest.NewRecorder()

			router.ServeHTTP(response, request)

			entries := reporter.Entries()
			if response.Code != http.StatusCreated {
				t.Logf("path=%s tunnel_opens=%v provider_calls=%d usage=%+v", path, tunnelOpens, providerCalls.Load(), entries)
			}
			require.Equalf(t, http.StatusCreated, response.Code, "gateway response: %s", response.Body.String())
			require.Equal(t, "provider-response", response.Body.String())
			require.Equal(t, int32(1), providerCalls.Load())
			require.Equal(t, genericAPIE2ERequestBodyHash, <-providerHashes)
			if tunnelOpens != nil {
				require.Equal(t, int32(1), tunnelOpens.Load())
			}
			require.Len(t, entries, 1)
			require.True(t, entries[0].ProviderDispatchKnown)
			require.True(t, entries[0].ProviderDispatched)
			require.Equal(t, string(path), entries[0].AgentRoutePath)
		})
	}
}

func (h *genericAPIE2EHarness) assertHTTPBidirectionalTrailers(t *testing.T, path app.RoutePath) {
	t.Helper()
	var providerCalls atomic.Int32
	requestTrailers := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		providerCalls.Add(1)
		_, err := io.Copy(io.Discard, request.Body)
		require.NoError(t, err)
		requestTrailers <- request.Trailer.Get("X-Request-Final")
		w.Header().Add("Trailer", "X-Response-Final")
		w.WriteHeader(http.StatusOK)
		_, err = io.WriteString(w, "trailer-response")
		require.NoError(t, err)
		w.Header().Set("X-Response-Final", "response-final")
	}))
	t.Cleanup(provider.Close)
	router, _, tunnelOpens := h.httpRouterForPath(t, path, provider.URL)
	request := httptest.NewRequest(http.MethodPost, "/v1/api/weather/current", bytes.NewBufferString("trailer-body"))
	request.Trailer = http.Header{"X-Request-Final": {"request-final"}}
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	require.Equalf(t, http.StatusOK, response.Code, "gateway response: %s", response.Body.String())
	require.Equal(t, "trailer-response", response.Body.String())
	require.Equal(t, "request-final", <-requestTrailers)
	require.Equal(t, "response-final", response.Result().Trailer.Get("X-Response-Final"))
	require.Equal(t, int32(1), providerCalls.Load())
	if tunnelOpens != nil {
		require.Equal(t, int32(1), tunnelOpens.Load())
	}
}

func (h *genericAPIE2EHarness) assertHTTPEarlyResponse(t *testing.T, path app.RoutePath) {
	t.Helper()
	firstUpload := bytes.Repeat([]byte("a"), 64<<10)
	body := newGenericAPIE2EBlockedBody(firstUpload)
	var providerCalls atomic.Int32
	providerRead := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		providerCalls.Add(1)
		require.NoError(t, http.NewResponseController(w).EnableFullDuplex())
		buffer := make([]byte, len(firstUpload))
		_, err := io.ReadFull(request.Body, buffer)
		require.NoError(t, err)
		close(providerRead)
		w.WriteHeader(http.StatusAccepted)
		_, err = io.WriteString(w, "early")
		require.NoError(t, err)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, err = io.Copy(io.Discard, request.Body)
		require.NoError(t, err)
		_, err = io.WriteString(w, "-late")
		require.NoError(t, err)
	}))
	t.Cleanup(func() {
		body.Release()
		provider.Close()
	})
	router, _, tunnelOpens := h.httpRouterForPath(t, path, provider.URL)
	gateway := httptest.NewServer(router)
	t.Cleanup(gateway.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL+"/v1/api/weather/current", body)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	requireReceive(t, providerRead, "provider did not receive the first upload chunk")
	early := make([]byte, len("early"))
	_, err = io.ReadFull(response.Body, early)
	require.NoError(t, err)
	require.Equal(t, "early", string(early), "client must receive response bytes while upload remains blocked")
	body.Release()
	late, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, "-late", string(late))
	requireReceive(t, body.closed, "gateway did not close the unfinished request body")
	require.Equal(t, http.StatusAccepted, response.StatusCode)
	require.Equal(t, int32(1), providerCalls.Load())
	if tunnelOpens != nil {
		require.Equal(t, int32(1), tunnelOpens.Load())
	}
}

type genericAPIE2EBlockedBody struct {
	mu        sync.Mutex
	first     []byte
	release   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	relOnce   sync.Once
}

func newGenericAPIE2EBlockedBody(first []byte) *genericAPIE2EBlockedBody {
	return &genericAPIE2EBlockedBody{
		first: append([]byte(nil), first...), release: make(chan struct{}), closed: make(chan struct{}),
	}
}

func (b *genericAPIE2EBlockedBody) Read(target []byte) (int, error) {
	b.mu.Lock()
	if len(b.first) > 0 {
		count := copy(target, b.first)
		b.first = b.first[count:]
		b.mu.Unlock()
		return count, nil
	}
	b.mu.Unlock()
	select {
	case <-b.release:
		return 0, io.EOF
	case <-b.closed:
		return 0, io.ErrClosedPipe
	}
}

func (b *genericAPIE2EBlockedBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func (b *genericAPIE2EBlockedBody) Release() { b.relOnce.Do(func() { close(b.release) }) }

func requireReceive(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal(message)
	}
}

func (h *genericAPIE2EHarness) httpRouterForPath(
	t *testing.T,
	path app.RoutePath,
	providerURL string,
) (*gin.Engine, *genericAPIE2EUsageReporter, *atomic.Int32) {
	t.Helper()
	return h.httpRouterWithGates(t, path, providerURL, genericAPIE2EGates{})
}

type genericAPIE2EGates struct {
	permissionErr error
	quotaErr      error
	limiterErr    error
}

func (h *genericAPIE2EHarness) httpRouterWithGates(
	t *testing.T,
	path app.RoutePath,
	providerURL string,
	gates genericAPIE2EGates,
) (*gin.Engine, *genericAPIE2EUsageReporter, *atomic.Int32) {
	t.Helper()
	route := genericAPIE2ERoute(providerURL)
	finder := genericAPIE2ERouteFinder{route: route}
	upstreams := genericapi.NewAPIUpstreamPicker(
		genericAPIE2EUpstreamIndex{upstream: route.upstream},
		genericAPIE2EBreakerFinder{},
	)
	local := genericapi.NewHTTPHandler(upstreams, genericapi.NewHTTPTransport(""))
	pick, remote, tunnelOpens := h.httpRoutePath(t, path, finder, local)
	reporter := &genericAPIE2EUsageReporter{}
	handler := genericapi.NewHandler(genericapi.HandlerOptions{
		Finder: finder, Permission: genericAPIE2EPermissionGate{err: gates.permissionErr}, Quota: genericAPIE2EQuotaGate{err: gates.quotaErr},
		Limiter:     genericAPIE2ELimiterGate{err: gates.limiterErr},
		AgentPicker: genericAPIE2EAgentPicker{pick: pick}, ExecutionCapabilities: genericAPIE2ECapabilityFinder{},
		Usage: genericapi.NewUsageBuilder(func() time.Time { return time.Unix(10, 0) }), Reporter: reporter,
		MasterUsageSupport: genericAPIE2EMasterUsageSupport{}, SourceAgentID: "source-a",
		Handlers: map[string]genericapi.ProtocolHandler{
			genericapi.ProtocolHTTP: genericapi.NewExecutionRouter("source-a", local, remote),
		},
	})
	return genericAPIE2ERouter(handler), reporter, tunnelOpens
}

func (h *genericAPIE2EHarness) httpRoutePath(
	t *testing.T,
	path app.RoutePath,
	finder genericapi.APIServiceRouteByIDFinder,
	local *genericapi.HTTPHandler,
) (genericapi.AgentPick, *genericapi.RemoteHTTPHandler, *atomic.Int32) {
	t.Helper()
	if path == app.RoutePathLocal {
		return genericapi.AgentPick{ExecutionAgentID: "source-a"}, nil, nil
	}
	target := genericapi.NewAPITargetHandler(finder, local)
	source := startGenericAPIE2ESessionPair(t, path, target, nil)
	opens := &atomic.Int32{}
	pick := genericapi.AgentPick{
		ExecutionAgentID: "execution-a", AgentRouteID: 42,
		Target: models.Agent{
			AgentID: "execution-a", Status: consts.StatusEnabled,
			HTTPAddresses:        `[{"url":"http://execution-a.invalid","tag":"direct"}]`,
			DirectInboundEnabled: path == app.RoutePathDirect, RelayInboundEnabled: path == app.RoutePathRelay,
		},
	}
	if path == app.RoutePathDirect {
		return pick, genericapi.NewRemoteHTTPHandler(genericapi.RemoteHTTPHandlerOptions{
			Direct: &genericAPIE2EDirectHTTPBuilder{session: source, opens: opens}, AddressTag: "direct",
		}), opens
	}
	return pick, genericapi.NewRemoteHTTPHandler(genericapi.RemoteHTTPHandlerOptions{
		Relay: &genericAPIE2ERelayHTTPOpener{session: source, opens: opens},
	}), opens
}

type genericAPIE2ERouteFixture struct {
	service  protocol.SyncedAPIService
	route    protocol.SyncedAPIRoute
	upstream protocol.SyncedAPIUpstream
}

func genericAPIE2ERoute(providerURL string) genericAPIE2ERouteFixture {
	return genericAPIE2ERouteFixture{
		service: protocol.SyncedAPIService{ID: 7, Slug: "weather", Name: "Weather", Status: consts.StatusEnabled},
		route: protocol.SyncedAPIRoute{
			ID: 9, ServiceID: 7, BackendID: 10, Slug: "current", Protocols: []string{genericapi.ProtocolHTTP},
			AllowedMethods: []string{http.MethodPost}, UpstreamPath: "/provider", Status: consts.StatusEnabled,
		},
		upstream: protocol.SyncedAPIUpstream{
			ID: 11, BackendID: 10, Name: "Primary", BaseURL: providerURL,
			AuthType: "none", Priority: 1, Weight: 1, Status: consts.StatusEnabled,
		},
	}
}

type genericAPIE2ERouteFinder struct{ route genericAPIE2ERouteFixture }

func (f genericAPIE2ERouteFinder) Find(service, requestPath, method, requestedProtocol string) (genericapi.ServiceRoute, string, error) {
	if service != f.route.service.Slug || requestPath != "/"+f.route.route.Slug || method != http.MethodPost || requestedProtocol != genericapi.ProtocolHTTP {
		return genericapi.ServiceRoute{}, "", genericapi.ErrExecutionUnavailable
	}
	return genericapi.ServiceRoute{Service: f.route.service, Route: f.route.route, Protocol: requestedProtocol}, "", nil
}

func (f genericAPIE2ERouteFinder) FindServiceRouteByID(serviceID, routeID uint) (genericapi.ServiceRoute, error) {
	if serviceID != f.route.service.ID || routeID != f.route.route.ID {
		return genericapi.ServiceRoute{}, genericapi.ErrExecutionUnavailable
	}
	return genericapi.ServiceRoute{Service: f.route.service, Route: f.route.route, Protocol: genericapi.ProtocolHTTP}, nil
}

type genericAPIE2EUpstreamIndex struct{ upstream protocol.SyncedAPIUpstream }

func (i genericAPIE2EUpstreamIndex) UpstreamsForBackend(backendID uint) []protocol.SyncedAPIUpstream {
	if backendID != i.upstream.BackendID {
		return nil
	}
	return []protocol.SyncedAPIUpstream{i.upstream}
}

type genericAPIE2EBreakerFinder struct{}

func (genericAPIE2EBreakerFinder) Healthy(uint) bool { return true }
func (genericAPIE2EBreakerFinder) TryAcquire(uint) (genericapi.APIBreakerPermit, bool) {
	return genericAPIE2EBreakerPermit{}, true
}

type genericAPIE2EBreakerPermit struct{}

func (genericAPIE2EBreakerPermit) Finish(genericapi.APIBreakerCompletion) {}

type genericAPIE2EPermissionGate struct{ err error }

func (g genericAPIE2EPermissionGate) AllowInvoke(context.Context, uint, uint, uint, uint) error {
	return g.err
}

type genericAPIE2EQuotaGate struct{ err error }

func (g genericAPIE2EQuotaGate) Allow(context.Context, billing.Request) error {
	return g.err
}

type genericAPIE2ELimiterGate struct{ err error }

func (g genericAPIE2ELimiterGate) Acquire(context.Context, genericapi.APIRequestFacts) (genericapi.APIPermit, error) {
	return nil, g.err
}

type genericAPIE2ECurrentServiceFinder struct{ service models.APIService }

func (f *genericAPIE2ECurrentServiceFinder) FindByID(context.Context, uint) (*models.APIService, error) {
	value := f.service
	return &value, nil
}

type genericAPIE2EAgentPicker struct{ pick genericapi.AgentPick }

func (p genericAPIE2EAgentPicker) Pick(uint, uint, uint, string) (genericapi.AgentPick, error) {
	return p.pick, nil
}

type genericAPIE2ECapabilityFinder struct{}

func (genericAPIE2ECapabilityFinder) SupportsGenericAPIExecution(string) bool { return true }

type genericAPIE2EMasterUsageSupport struct{}

func (genericAPIE2EMasterUsageSupport) SupportsGenericAPIUsage() bool { return true }

type genericAPIE2EUsageReporter struct {
	mu      sync.Mutex
	entries []protocol.APIUsageEntry
}

func (r *genericAPIE2EUsageReporter) EnqueueAPI(entry protocol.APIUsageEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
	return nil
}

func (r *genericAPIE2EUsageReporter) Entries() []protocol.APIUsageEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.APIUsageEntry(nil), r.entries...)
}

func genericAPIE2ERouter(handler *genericapi.Handler) *gin.Engine {
	router := gin.New()
	v1 := router.Group("/v1")
	v1.Use(func(c *gin.Context) {
		c.Set(consts.CtxKeyUserInfo, &app.UserInfo{UserID: 5, GroupID: 3, TokenID: 2})
		c.Next()
	})
	genericapi.RegisterRoutes(v1, handler)
	return router
}

type genericAPIE2ERelayHTTPOpener struct {
	session *agenttunnel.Session
	opens   *atomic.Int32
}

func (o *genericAPIE2ERelayHTTPOpener) OpenHTTPAPIStream(ctx context.Context, open app.APIOpen) (app.HTTPAPIStream, error) {
	o.opens.Add(1)
	return o.session.OpenHTTPAPIStream(ctx, open)
}

type genericAPIE2EDirectHTTPBuilder struct {
	session *agenttunnel.Session
	opens   *atomic.Int32
}

func (b *genericAPIE2EDirectHTTPBuilder) BuildDirectHTTPAPITransport(context.Context, agentproxy.DirectSessionTarget) (agentproxy.DirectHTTPAPITransport, error) {
	return genericAPIE2EDirectHTTPTransport{session: b.session, opens: b.opens}, nil
}

type genericAPIE2EDirectHTTPTransport struct {
	session *agenttunnel.Session
	opens   *atomic.Int32
}

func (genericAPIE2EDirectHTTPTransport) TransportIdentity() agentproxy.DirectTransportIdentity {
	return agentproxy.DirectTransportIdentity{}
}

func (t genericAPIE2EDirectHTTPTransport) AcquireHTTPAPIStream(context.Context) (agentproxy.DirectHTTPAPIStreamReservation, error) {
	return genericAPIE2EDirectHTTPReservation{session: t.session, opens: t.opens}, nil
}

type genericAPIE2EDirectHTTPReservation struct {
	session *agenttunnel.Session
	opens   *atomic.Int32
}

func (genericAPIE2EDirectHTTPReservation) TransportIdentity() agentproxy.DirectTransportIdentity {
	return agentproxy.DirectTransportIdentity{}
}
func (genericAPIE2EDirectHTTPReservation) AddressFingerprint() string { return "e2e-direct" }
func (r genericAPIE2EDirectHTTPReservation) OpenHTTPAPIStream(ctx context.Context, open app.APIOpen) (app.HTTPAPIStream, error) {
	r.opens.Add(1)
	return r.session.OpenHTTPAPIStream(ctx, open)
}
func (genericAPIE2EDirectHTTPReservation) Release() {}

func startGenericAPIE2ESessionPair(
	t *testing.T,
	path app.RoutePath,
	httpTarget agenttunnel.APITargetHandler,
	webSocketTarget agenttunnel.WebSocketTargetHandler,
) *agenttunnel.Session {
	t.Helper()
	client, peer := genericAPIE2EWebSocketPair(t)
	limits := wire.Limits{
		MaxMetadataBytes: 64 << 10, MaxDataBytes: 4 << 10, InitialStreamWindow: 64 << 10,
		MaxQueuedSessionBytes: 1 << 20, MaxConcurrentStreams: 8,
	}
	direction := agenttunnel.SessionDirectionRelay
	sourceOptions := agenttunnel.SessionOptions{Direction: direction, PingInterval: time.Hour, PongTimeout: time.Hour}
	targetOptions := agenttunnel.SessionOptions{
		Direction: direction, PingInterval: time.Hour, PongTimeout: time.Hour,
		TargetHandler: agenttunnel.NewTargetHandler(agenttunnel.TargetHandlerOptions{
			TargetAgentID: "execution-a", Router: http.NotFoundHandler(),
		}),
		APITargetHandler: httpTarget, WebSocketTargetHandler: webSocketTarget,
	}
	if path == app.RoutePathDirect {
		sourceOptions.Direction = agenttunnel.SessionDirectionDirectOutgoing
		targetOptions.Direction = agenttunnel.SessionDirectionDirectIncoming
		targetOptions.BoundSourceAgentID = "source-a"
		targetOptions.AdmissionDeadline = time.Now().Add(time.Hour)
		targetOptions.SourceEnabled = func(source string) bool { return source == "source-a" }
		targetOptions.TargetStatusEnabled = func() bool { return true }
	}
	source := agenttunnel.NewSession(client, 21, limits, sourceOptions)
	target := agenttunnel.NewSession(peer, 22, limits, targetOptions)
	var runs sync.WaitGroup
	runs.Add(2)
	go func() { defer runs.Done(); _ = source.Run(t.Context()) }()
	go func() { defer runs.Done(); _ = target.Run(t.Context()) }()
	t.Cleanup(func() {
		source.Cancel(context.Canceled)
		target.Cancel(context.Canceled)
		runs.Wait()
	})
	return source
}

func genericAPIE2EWebSocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		connection, err := upgrader.Upgrade(w, request, nil)
		if err == nil {
			accepted <- connection
		}
	}))
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	peer := <-accepted
	t.Cleanup(func() {
		_ = client.Close()
		_ = peer.Close()
		server.Close()
	})
	return client, peer
}
