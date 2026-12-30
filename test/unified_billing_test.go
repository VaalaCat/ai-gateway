package test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent"
	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master"
	masterbilling "github.com/VaalaCat/ai-gateway/internal/master/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/datatypes"
)

const unifiedChat = `{"model":"t12-model","messages":[{"role":"user","content":"hello"}]}`
const unifiedResponse = `{"id":"chat-t12","object":"chat.completion","created":1700000000,"model":"t12-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`

// unifiedLink 只在测试中隔离一台 Agent 的控制与上传链路。
type unifiedLink struct {
	mu      sync.Mutex
	down    bool
	control net.Conn
	uploads chan unifiedUpload
}
type unifiedUpload struct {
	header http.Header
	body   []byte
}
type unifiedConnKey struct{}

func newUnifiedLink(t *testing.T, target string, capture bool) (*unifiedLink, *httptest.Server) {
	t.Helper()
	dest, err := url.Parse(target)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(dest)
	link := &unifiedLink{uploads: make(chan unifiedUpload, 32)}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		link.mu.Lock()
		if link.down {
			link.mu.Unlock()
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/ws/agent" {
			link.control, _ = r.Context().Value(unifiedConnKey{}).(net.Conn)
		}
		link.mu.Unlock()
		if capture && r.URL.Path == "/api/agents/usage" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(400)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			select {
			case link.uploads <- unifiedUpload{r.Header.Clone(), body}:
			default:
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, unifiedConnKey{}, c)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return link, srv
}

func (l *unifiedLink) disconnect(disconnected bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = disconnected
	if disconnected && l.control != nil {
		_ = l.control.Close()
	}
}

type unifiedFixture struct {
	master                                *master.Server
	web                                   *httptest.Server
	first, second                         models.User
	allowed, other, denied                models.Token
	primary, fallback                     models.Channel
	group, token, channel                 billing.Quota
	source                                billing.FundingSource
	primaryCalls, fallbackCalls, apiCalls atomic.Int32
}

func newUnifiedFixture(t *testing.T, channelPeriod billing.Period) *unifiedFixture {
	t.Helper()
	f := &unifiedFixture{}
	modelProvider := func(counter *atomic.Int32) *httptest.Server {
		p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			counter.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, unifiedResponse)
		}))
		t.Cleanup(p.Close)
		return p
	}
	p1, p2 := modelProvider(&f.primaryCalls), modelProvider(&f.fallbackCalls)
	apiProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.apiCalls.Add(1)
		if websocket.IsWebSocketUpgrade(r) {
			u := websocket.Upgrader{}
			ws, e := u.Upgrade(w, r, nil)
			if e == nil {
				defer ws.Close()
				_ = ws.WriteMessage(websocket.TextMessage, []byte("t12"))
			}
			return
		}
		_, _ = io.WriteString(w, "t12")
	}))
	t.Cleanup(apiProvider.Close)
	dir := t.TempDir()
	cfg := newTestMasterRuntimeConfig(t, "127.0.0.1:0")
	cfg.Master.DBPath = filepath.Join(dir, "core.db")
	cfg.Master.LogDBPath = filepath.Join(dir, "log.db")
	cfg.Master.LegacyDBPath = filepath.Join(dir, "legacy.db")
	m, err := master.New(cfg, zap.NewNop())
	require.NoError(t, err)
	f.master = m
	f.web = httptest.NewServer(m.Router)
	t.Cleanup(func() {
		f.web.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, m.Shutdown(ctx))
	})
	group := models.UserGroup{Name: "unified-group"}
	require.NoError(t, m.DB.Create(&group).Error)
	mutation := dao.NewAdminMutation(dao.NewContext(m.App)).Billing()
	for i, user := range []*models.User{&f.first, &f.second} {
		*user = models.User{Username: []string{"unified-first", "unified-second"}[i], GroupID: group.ID, Status: 1}
		require.NoError(t, m.DB.Create(user).Error)
		_, err = mutation.EnsureWallet(user.ID, 900000, 0)
		require.NoError(t, err)
	}
	for i, tok := range []*models.Token{&f.allowed, &f.other, &f.denied} {
		*tok = models.Token{UserID: []uint{f.first.ID, f.second.ID, f.first.ID}[i], Key: []string{"sk-t12-first", "sk-t12-other", "sk-t12-denied"}[i], Name: "t12", Status: 1, ExpiredAt: -1, APIRoleMode: models.APIRoleModeExplicit}
		require.NoError(t, m.DB.Create(tok).Error)
	}
	model := models.ModelConfig{ModelName: "t12-model", InputPrice: 1000, OutputPrice: 2000}
	require.NoError(t, m.DB.Create(&model).Error)
	for i, ch := range []*models.Channel{&f.primary, &f.fallback} {
		*ch = models.Channel{ChannelCore: models.ChannelCore{Name: []string{"t12-primary", "t12-fallback"}[i], Type: 1, Status: 1, BaseURL: []string{p1.URL, p2.URL}[i], Priority: 10 - i, Weight: 1}, Key: "provider-key", Models: model.ModelName}
		require.NoError(t, m.DB.Create(ch).Error)
	}
	service := models.APIService{Slug: "t12", Name: "T12", PricePerCall: billing.UnitsPerDollar, Status: 1}
	require.NoError(t, m.DB.Create(&service).Error)
	backend := models.APIBackend{APIServiceID: service.ID, Name: "t12"}
	require.NoError(t, m.DB.Create(&backend).Error)
	route := models.APIRoute{APIServiceID: service.ID, BackendID: backend.ID, Slug: "one", Protocols: datatypes.JSONSlice[models.APIProtocol]{models.APIProtocolHTTP, models.APIProtocolWebSocket}, AllowedMethods: datatypes.JSONSlice[string]{http.MethodPost, http.MethodGet}, UpstreamPath: "/provider", Status: 1}
	require.NoError(t, m.DB.Create(&route).Error)
	require.NoError(t, m.DB.Create(&models.APIUpstream{BackendID: backend.ID, Name: "t12", BaseURL: apiProvider.URL, Weight: 1, AuthType: models.APIUpstreamAuthNone, Status: 1}).Error)
	role := models.Role{Key: "t12-invoke", Name: "T12 invoke", Status: 1}
	require.NoError(t, m.DB.Create(&role).Error)
	permission := models.Permission{Resource: models.APIResourceService, ResourceID: service.ID, Action: models.APIPermissionInvoke}
	require.NoError(t, m.DB.Create(&permission).Error)
	require.NoError(t, m.DB.Create(&models.RolePermission{RoleID: role.ID, PermissionID: permission.ID}).Error)
	for _, token := range []models.Token{f.allowed, f.other} {
		require.NoError(t, m.DB.Create(&models.RoleBinding{PrincipalType: models.APIPrincipalToken, PrincipalID: token.ID, RoleID: role.ID}).Error)
	}
	life := billing.Period{Kind: billing.PeriodLifetime}
	for _, q := range []struct {
		out    *billing.Quota
		owner  billing.OwnerType
		id     uint
		limit  int64
		period billing.Period
	}{
		{&f.group, billing.OwnerGroup, group.ID, 6, life},
		{&f.token, billing.OwnerToken, f.allowed.ID, 4, life},
		{&f.channel, billing.OwnerChannel, f.primary.ID, 1, channelPeriod},
	} {
		*q.out = billing.Quota{OwnerType: q.owner, OwnerID: q.id, QuotaSpec: billing.QuotaSpec{Metric: billing.MetricCalls, Limit: q.limit, Period: q.period}}
		require.NoError(t, mutation.CreateQuota(q.out))
	}
	plan := models.Plan{Name: "t12-only-first", DurationDays: 2, Priority: 1, Quotas: datatypes.JSONSlice[billing.QuotaSpec]{{Metric: billing.MetricBilledCost, Limit: 500000, Period: life}}}
	require.NoError(t, mutation.CreatePlan(&plan))
	f.source, err = masterbilling.OpenSubscription(dao.NewContext(m.App), masterbilling.OpenSubscriptionInput{UserID: f.first.ID, PlanID: plan.ID, OperationID: "t12-grant", Grant: true, StartsAt: time.Now()})
	require.NoError(t, err)
	return f
}

func (f *unifiedFixture) startAgent(t *testing.T, id, target string) (*agent.Server, string, func()) {
	t.Helper()
	if err := f.master.DB.FirstOrCreate(&models.Agent{AgentID: id, Secret: id + "-secret", Name: id, Status: 1}, models.Agent{AgentID: id}).Error; err != nil {
		t.Fatal(err)
	}
	creds := filepath.Join(t.TempDir(), "creds.json")
	require.NoError(t, os.WriteFile(creds, []byte(`{"agent_id":"`+id+`","secret":"`+id+`-secret"}`), 0600))
	cfg := &config.AgentRuntimeConfig{Agent: config.AgentConfig{MasterURL: target, CredentialsFile: creds, Cache: config.AgentCacheConfig{TokenCapacity: 64, UserCapacity: 64}}, Runtime: config.RuntimeConfig{RelayTimeout: 10, ReportFlushInterval: 1, FullSyncInterval: 3600}}
	a, err := agent.New(cfg, zap.NewNop())
	require.NoError(t, err)
	bg, err := a.PrepareBackground(t.Context())
	require.NoError(t, err)
	bg.Commit()
	web := httptest.NewServer(a.Router)
	var once sync.Once
	closeAgent := func() {
		once.Do(func() {
			web.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, a.Shutdown(ctx))
		})
	}
	t.Cleanup(closeAgent)
	require.Eventually(t, func() bool { return a.Store.APIIndex.RequireReady() == nil && a.Store.ChannelCount() == 2 }, 10*time.Second, 20*time.Millisecond)
	return a, web.URL, closeAgent
}

func unifiedRequest(t *testing.T, base, path, key, body string, status int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 12 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, string(payload))
	return resp.Header.Get(consts.HeaderXRequestID)
}

func (f *unifiedFixture) requireFacts(t *testing.T, modelsCount, apiCount int64) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var modelCount, apiBillingLogCount int64
		assert.NoError(c, f.master.DB.Model(&models.BillingLog{}).Count(&modelCount).Error)
		assert.NoError(c, f.master.DB.Model(&models.APIBillingLog{}).Where("total_cost > 0").Count(&apiBillingLogCount).Error)
		assert.Equal(c, modelsCount, modelCount, "model facts")
		assert.Equal(c, apiCount, apiBillingLogCount, "paid API facts")
	}, 12*time.Second, 20*time.Millisecond)
}

func TestUnifiedBillingTwoAgents(t *testing.T) {
	resetAt := time.Now().UTC().Add(12 * time.Second).Truncate(time.Second)
	f := newUnifiedFixture(t, billing.Period{Kind: billing.PeriodInterval, Anchor: resetAt, Duration: time.Hour})
	a, first, _ := f.startAgent(t, "t12-a", f.web.URL)
	b, second, _ := f.startAgent(t, "t12-b", f.web.URL)
	require.NotSame(t, a.Store, b.Store)
	require.Equal(t, 2, f.master.Hub.ConnectedAgents())
	unifiedRequest(t, first, "/v1/chat/completions", f.allowed.Key, unifiedChat, 200)
	f.requireFacts(t, 1, 0)
	var firstLog models.BillingLog
	require.NoError(t, f.master.DB.Take(&firstLog).Error)
	require.Equal(t, f.primary.ID, firstLog.ChannelID)
	var firstUse models.QuotaUsage
	require.NoError(t, f.master.DB.Where("quota_id = ?", f.channel.ID).Take(&firstUse).Error)
	require.EqualValues(t, 1, firstUse.Used)
	channelOwner := billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: f.primary.ID}
	owners := []billing.QuotaOwner{channelOwner}
	require.Eventually(t, func() bool { return len(a.Store.GetBudget(t.Context(), owners, time.Now()).Usages) == 1 }, 5*time.Second, 20*time.Millisecond)
	// B 的全量同步早于结算。B 不收 A 的定向用量；在测试中标旧以触发正常后台刷新。
	require.Empty(t, b.Store.GetBudget(t.Context(), owners, time.Now()).Usages)
	b.Store.InvalidateBudget(owners)
	require.Eventually(t, func() bool { return len(b.Store.GetBudget(t.Context(), owners, time.Now()).Usages) == 1 }, 5*time.Second, 20*time.Millisecond)
	unifiedRequest(t, second, "/v1/chat/completions", f.other.Key, unifiedChat, 200)
	unifiedRequest(t, first, "/v1/api/t12/one", f.allowed.Key, "", 200)
	f.requireFacts(t, 2, 1)
	require.EqualValues(t, 1, f.primaryCalls.Load())
	require.EqualValues(t, 1, f.fallbackCalls.Load())
	var logs []models.BillingLog
	require.NoError(t, f.master.DB.Order("id").Find(&logs).Error)
	require.Equal(t, f.source.ID, logs[0].FundingSourceID)
	require.Equal(t, f.primary.ID, logs[0].ChannelID)
	require.EqualValues(t, 20000, logs[0].TotalCost)
	require.Equal(t, f.fallback.ID, logs[1].ChannelID)
	require.NotEqual(t, f.source.ID, logs[1].FundingSourceID)
	var apiBillingLog models.APIBillingLog
	require.NoError(t, f.master.DB.Take(&apiBillingLog).Error)
	require.Equal(t, f.source.ID, apiBillingLog.FundingSourceID)
	require.EqualValues(t, 100000, apiBillingLog.TotalCost)
	for id, want := range map[uint]int64{f.group.ID: 3, f.token.ID: 2, f.channel.ID: 1} {
		var used models.QuotaUsage
		require.NoError(t, f.master.DB.Where("quota_id = ?", id).Take(&used).Error)
		require.Equal(t, want, used.Used)
	}
	balances, err := dao.NewAdminQuery(dao.NewContext(f.master.App)).Billing().WalletBalances([]uint{f.first.ID, f.second.ID})
	require.NoError(t, err)
	require.EqualValues(t, 900000, balances[f.first.ID].Remaining)
	require.EqualValues(t, 880000, balances[f.second.ID].Remaining)
	var ch models.Channel
	require.NoError(t, f.master.DB.First(&ch, f.primary.ID).Error)
	require.EqualValues(t, 1, ch.Status)
	t.Logf("独立钱包=%+v；第一位订阅记账 model=%d API=%d；组/Token/渠道调用=3/2/1，第二 Agent 换到备用渠道", balances, logs[0].TotalCost, apiBillingLog.TotalCost)
	// 跨真实入口时间，B 复用缓存规则，但不再使用上一周期的累计。
	require.Less(t, logs[1].StartedAt, resetAt.Unix())
	require.Equal(t, f.channel.Period.StartAt(time.Unix(logs[0].StartedAt, 0)), firstUse.PeriodStart)
	time.Sleep(time.Until(resetAt))
	unifiedRequest(t, second, "/v1/chat/completions", f.other.Key, unifiedChat, 200)
	f.requireFacts(t, 3, 1)
	require.EqualValues(t, 2, f.primaryCalls.Load())
	require.EqualValues(t, 1, f.fallbackCalls.Load())
	require.NoError(t, f.master.DB.First(&ch, f.primary.ID).Error)
	require.EqualValues(t, 1, ch.Status)
	var windows []models.QuotaUsage
	require.NoError(t, f.master.DB.Where("quota_id = ?", f.channel.ID).Order("period_start").Find(&windows).Error)
	require.Len(t, windows, 2)
	require.Equal(t, firstUse, windows[0])
	require.Equal(t, resetAt.Unix(), windows[1].PeriodStart)
	require.EqualValues(t, 1, windows[1].Used)
}

func TestUnifiedBillingOfflineReplay(t *testing.T) {
	f := newUnifiedFixture(t, billing.Period{Kind: billing.PeriodLifetime})
	link, proxy := newUnifiedLink(t, f.web.URL, true)
	a, first, _ := f.startAgent(t, "t12-a", proxy.URL)
	_, second, _ := f.startAgent(t, "t12-b", f.web.URL)
	// 先确认允许、拒绝、以及两台的真实控制连接。
	unifiedRequest(t, first, "/v1/api/t12/one", f.allowed.Key, "", 200)
	unifiedRequest(t, first, "/v1/api/t12/one", f.denied.Key, "", 403)
	unifiedRequest(t, second, "/v1/api/t12/one", f.other.Key, "", 200)
	f.requireFacts(t, 0, 2)
	link.disconnect(true)
	require.Eventually(t, func() bool { return a.Syncer.CurrentControlSession() == nil && f.master.Hub.ConnectedAgents() == 1 }, 8*time.Second, 20*time.Millisecond)
	offlineID := unifiedRequest(t, first, "/v1/api/t12/one", f.allowed.Key, "", 200)
	require.NotEmpty(t, offlineID)
	unifiedRequest(t, first, "/v1/chat/completions", f.allowed.Key, unifiedChat, 200)
	unifiedRequest(t, first, "/v1/api/t12/one", f.denied.Key, "", 403)
	unifiedRequest(t, first, "/v1/api/t12/one", "sk-t12-never-seen", "", 401)
	ws, resp, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(first, "http")+"/v1/api/t12/one", http.Header{"Authorization": {"Bearer " + f.allowed.Key}})
	require.NoError(t, err)
	require.EqualValues(t, 101, resp.StatusCode)
	_, payload, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "t12", string(payload))
	_ = ws.Close()
	unifiedRequest(t, second, "/v1/api/t12/one", f.other.Key, "", 200)
	f.requireFacts(t, 0, 3)
	require.Eventually(t, func() bool { return a.Reporter.PendingCount() >= 3 }, 5*time.Second, 20*time.Millisecond)
	link.disconnect(false)
	require.Eventually(t, func() bool { return f.master.Hub.ConnectedAgents() == 2 }, 12*time.Second, 20*time.Millisecond)
	f.requireFacts(t, 1, 5)
	require.Eventually(t, func() bool { return a.Reporter.PendingCount() == 0 }, 10*time.Second, 20*time.Millisecond)
	var replayed int
	for {
		select {
		case saved := <-link.uploads:
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.web.URL+"/api/agents/usage", bytes.NewReader(saved.body))
			require.NoError(t, err)
			req.Header = saved.header
			res, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			require.EqualValues(t, 200, res.StatusCode)
			replayed++
		default:
			require.GreaterOrEqual(t, replayed, 2)
			f.requireFacts(t, 1, 5)
			var apiBillingLog models.APIBillingLog
			require.NoError(t, f.master.DB.First(&apiBillingLog, "request_id = ?", offlineID).Error)
			require.Equal(t, f.source.ID, apiBillingLog.FundingSourceID)
			t.Logf("断开 A（B 在线）；离线 HTTP / WS / 模型恢复后共 2 API+1模型；重投 %d 个真实上传批次仍 5 API+1模型", replayed)
			return
		}
	}
}

// TestUnifiedBillingBudgetRPCNoReply 保持控制连接，不返回指定计费 RPC。
func TestUnifiedBillingBudgetRPCNoReply(t *testing.T) {
	f := newUnifiedFixture(t, billing.Period{Kind: billing.PeriodLifetime})
	var budgetCalls, quotaNotices, uploadErrors atomic.Int32
	var dropBudget atomic.Bool
	target, err := url.Parse(f.web.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.URL.Path == "/api/agents/usage" && resp.StatusCode >= 500 {
			uploadErrors.Add(1)
		}
		return nil
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/agent" {
			proxy.ServeHTTP(w, r)
			return
		}
		header := http.Header{consts.HeaderXAgentID: {r.Header.Get(consts.HeaderXAgentID)}, consts.HeaderXAgentSecret: {r.Header.Get(consts.HeaderXAgentSecret)}}
		upstream, _, err := websocket.DefaultDialer.DialContext(r.Context(), "ws"+strings.TrimPrefix(f.web.URL, "http")+r.URL.RequestURI(), header)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		upgrade := websocket.Upgrader{}
		client, err := upgrade.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer client.Close()
		copyMessages := func(from, to *websocket.Conn, towardMaster bool) {
			for {
				kind, frame, err := from.ReadMessage()
				if err != nil {
					return
				}
				var envelope struct{ Method string }
				if json.Unmarshal(frame, &envelope) == nil {
					if towardMaster && envelope.Method == consts.RPCSyncFetchBudget {
						budgetCalls.Add(1)
						if dropBudget.Load() {
							continue
						}
					} else if !towardMaster && envelope.Method == consts.RPCSyncQuotaUsages {
						quotaNotices.Add(1)
					}
				}
				if err := to.WriteMessage(kind, frame); err != nil {
					return
				}
			}
		}
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			defer upstream.Close()
			copyMessages(client, upstream, true)
		}()
		copyMessages(upstream, client, false)
		_ = client.Close()
		<-finished
	}))
	t.Cleanup(control.Close)
	a, base, _ := f.startAgent(t, "t12-budget-rpc", control.URL)
	// 1. 首次认证附带预算，随后热请求都不补拉预算。
	for range 2 {
		unifiedRequest(t, base, "/v1/chat/completions", f.allowed.Key, unifiedChat, 200)
	}
	require.Zero(t, budgetCalls.Load())
	f.requireFacts(t, 2, 0)
	require.Eventually(t, func() bool { return quotaNotices.Load() == 2 }, 4*time.Second, 20*time.Millisecond)
	// 2. 已有预算且刷新不回包，请求仍直接发往上游。
	dropBudget.Store(true)
	owners := []billing.QuotaOwner{{OwnerType: billing.OwnerChannel, OwnerID: f.primary.ID}}
	started := time.Now()
	a.Store.InvalidateBudget(owners)
	unifiedRequest(t, base, "/v1/chat/completions", f.allowed.Key, unifiedChat, 200)
	hotElapsed := time.Since(started)
	require.Less(t, hotElapsed, 2*time.Second)
	require.Eventually(t, func() bool { return budgetCalls.Load() == 1 }, 2*time.Second, 20*time.Millisecond)
	// 3. 填满预算 LRU，但不改令牌、路由或身份缓存。一次冷查超时后只跳过未知项。
	dummy := protocol.BudgetData{Owners: make([]billing.QuotaOwner, protocol.FetchBudgetMaxOwners)}
	for i := range dummy.Owners {
		dummy.Owners[i] = billing.QuotaOwner{OwnerType: billing.OwnerChannel, OwnerID: uint(i + 1000)}
	}
	a.Store.ApplyBudget(dummy)
	started = time.Now()
	unifiedRequest(t, base, "/v1/chat/completions", f.allowed.Key, unifiedChat, 200)
	coldElapsed := time.Since(started)
	timeout := time.Duration(a.Store.Settings().CacheLoadTimeoutMs) * time.Millisecond
	require.GreaterOrEqual(t, coldElapsed, timeout)
	require.EqualValues(t, 2, budgetCalls.Load())
	require.Equal(t, 1, f.master.Hub.ConnectedAgents())
	f.requireFacts(t, 4, 0)
	require.Eventually(t, func() bool { return quotaNotices.Load() == 4 }, 4*time.Second, 20*time.Millisecond)
	t.Logf("已接收模型=4，附带/热=0 计费 RPC，旧值后台=1（响应 %s），纯计费冷缺失=1 阻塞 RPC（响应 %s），均只在结算后收到通知", hotElapsed, coldElapsed)
	// 4. SQLite 拒绝累计写入，模型业务响应已完成，上传失败后仍待重试。
	dropBudget.Store(false)
	require.Eventually(t, func() bool { return a.Reporter.PendingCount() == 0 }, 4*time.Second, 20*time.Millisecond)
	query := dao.NewAdminQuery(dao.NewContext(f.master.App)).Billing()
	readGroup := func() []billing.QuotaUsage {
		rows, err := query.LoadQuotaUsages([]billing.QuotaUsageKey{{QuotaID: f.group.ID}})
		require.NoError(t, err)
		return rows
	}
	before := readGroup()
	require.Len(t, before, 1)
	require.EqualValues(t, 4, before[0].Used)
	require.NoError(t, f.master.DB.Exec(`CREATE TRIGGER t12_reject_usage BEFORE INSERT ON quota_usages BEGIN SELECT RAISE(ABORT, 'T12 core rejects usage writes'); END`).Error)
	unifiedRequest(t, base, "/v1/chat/completions", f.other.Key, unifiedChat, 200)
	require.Eventually(t, func() bool { return uploadErrors.Load() > 0 && a.Reporter.PendingCount() > 0 }, 5*time.Second, 20*time.Millisecond)
	f.requireFacts(t, 4, 0)
	require.Equal(t, before, readGroup())
	wallet, err := query.WalletBalances([]uint{f.second.ID})
	require.NoError(t, err)
	require.Equal(t, dao.WalletBalance{Remaining: 900000}, wallet[f.second.ID])
	require.EqualValues(t, 4, quotaNotices.Load())
	require.NoError(t, f.master.DB.Exec(`DROP TRIGGER t12_reject_usage`).Error)
	f.requireFacts(t, 5, 0)
	require.Eventually(t, func() bool { return quotaNotices.Load() == 5 && a.Reporter.PendingCount() == 0 }, 10*time.Second, 20*time.Millisecond)
	var recovered models.BillingLog
	require.NoError(t, f.master.DB.Take(&recovered, "user_id = ?", f.second.ID).Error)
	require.EqualValues(t, 20000, recovered.TotalCost)
	require.EqualValues(t, 5, readGroup()[0].Used)
	wallet, err = query.WalletBalances([]uint{f.second.ID})
	require.NoError(t, err)
	require.Equal(t, dao.WalletBalance{Remaining: 880000, Used: 20000}, wallet[f.second.ID])
}
