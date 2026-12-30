package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent"
	agentappkg "github.com/VaalaCat/ai-gateway/internal/agent/app"
	"github.com/VaalaCat/ai-gateway/internal/agent/auth"
	bodypkg "github.com/VaalaCat/ai-gateway/internal/agent/body"
	"github.com/VaalaCat/ai-gateway/internal/agent/cache"
	agentrelay "github.com/VaalaCat/ai-gateway/internal/agent/relay"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/backend"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/upstream"
	"github.com/VaalaCat/ai-gateway/internal/agent/reporter"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/VaalaCat/ai-gateway/internal/pkg/ws"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/datatypes"
)

func TestEndToEndFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, _ := zap.NewDevelopment()

	// ======= 1. Start Master =======
	masterCfg := newTestMasterRuntimeConfig(t, ":0")
	srv, err := master.New(masterCfg, logger)
	if err != nil {
		t.Fatalf("new master: %v", err)
	}
	// 只拦下第一次真实接收回执，让 agent 在 master 记账后仍未确认。
	firstIngest := make(chan *httptest.ResponseRecorder, 1)
	releaseFirstIngest := make(chan struct{})
	var ingests atomic.Int32
	masterTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/usage" || ingests.Add(1) != 1 {
			srv.Router.ServeHTTP(w, r)
			return
		}
		receipt := httptest.NewRecorder()
		srv.Router.ServeHTTP(receipt, r)
		if receipt.Code != http.StatusOK {
			t.Errorf("master ingest: %d %s", receipt.Code, receipt.Body.String())
		}
		firstIngest <- receipt
		select {
		case <-r.Context().Done():
		case <-releaseFirstIngest:
		}
	}))
	defer masterTS.Close()
	defer close(releaseFirstIngest)

	// ======= 2. Setup data via API =======
	// Create admin
	srv.InitAdminUser("admin", "admin123")

	// Login
	jwt := login(t, masterTS.URL, "admin", "admin123")

	// Helper for authed requests
	doReq := func(method, path string, body any) *http.Response {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req, _ := http.NewRequest(method, masterTS.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// Create normal user with quota
	resp := doReq("POST", "/api/admin/users", map[string]any{"username": "user1", "password": "pass", "role": 1})
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create user: %d %s", resp.StatusCode, body)
	}
	var user map[string]any
	json.NewDecoder(resp.Body).Decode(&user)
	resp.Body.Close()
	userID := uint(user["id"].(float64))

	// Top up user quota
	resp = doReq("PUT", fmt.Sprintf("/api/admin/users/%d/quota", userID), map[string]any{"delta": 100000})
	resp.Body.Close()

	// Create mock upstream server
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"choices": []map[string]any{{"message": map[string]string{"content": "Hello from test!"}}},
			"usage":   map[string]int{"prompt_tokens": 100, "completion_tokens": 50},
		})
	}))
	defer mockUpstream.Close()

	// Create channel pointing to mock upstream
	resp = doReq("POST", "/api/admin/channels", map[string]any{
		"name":     "test-channel",
		"type":     1,
		"key":      "test-upstream-key",
		"base_url": mockUpstream.URL,
		"models":   "gpt-4o",
	})
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create channel: %d %s", resp.StatusCode, body)
	}
	resp.Body.Close()

	// Create model config
	resp = doReq("POST", "/api/admin/models", map[string]any{
		"model_name":   "gpt-4o",
		"input_price":  2.5,
		"output_price": 10.0,
	})
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create model: %d %s", resp.StatusCode, body)
	}
	resp.Body.Close()

	// Create token for user
	resp = doReq("POST", "/api/admin/tokens", map[string]any{
		"user_id": userID,
		"name":    "test-token",
	})
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create token: %d %s", resp.StatusCode, body)
	}
	var tokenResp map[string]any
	json.NewDecoder(resp.Body).Decode(&tokenResp)
	resp.Body.Close()
	apiKey := tokenResp["key"].(string)

	// Create agent credentials in master DB
	srv.DB.Create(&models.Agent{AgentID: "test-agent", Secret: "test-secret", Name: "test", Status: 1})

	// ======= 3. Setup Agent-side components =======
	wsURL := "ws" + strings.TrimPrefix(masterTS.URL, "http") + "/ws/agent"
	wsHeaders := http.Header{}
	wsHeaders.Set(consts.HeaderXAgentID, "test-agent")
	wsHeaders.Set(consts.HeaderXAgentSecret, "test-secret")
	client, err := ws.Dial(context.Background(), wsURL, logger, wsHeaders)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	agentBus := eventbus.NewMemoryBus()
	store := cache.NewStore(client, config.AgentCacheConfig{})

	// Bridge WS to local EventBus
	bridge := cache.NewWSBridge(client, store, agentBus, logger)
	bridge.Start()

	// Syncer
	syncer := cache.NewSyncer(store, client, agentBus, logger, 5*time.Minute)
	syncer.SubscribeEvents()

	// Full sync
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := syncer.FullSync(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}

	// LRU 实体（token / user）不参与 FullSync——只走 push apply-if-present 或 miss → RPC fetch
	if store.ChannelCount() == 0 {
		t.Error("no channels synced")
	}
	if store.ModelConfigCount() == 0 {
		t.Error("no model configs synced")
	}
	t.Logf("synced: channels=%d models=%d version=%d (token LRU populated lazily)",
		store.ChannelCount(), store.ModelConfigCount(), store.Version())

	// Token 走 LRU miss → RPC fetch
	token := store.GetToken(ctx, apiKey)
	if token == nil {
		t.Fatal("API key not found via LRU miss + RPC fetch")
	}

	// Verify channel index
	channels := store.GetChannelsForModel("gpt-4o")
	if len(channels) == 0 {
		t.Fatal("no channels for gpt-4o in cache")
	}

	// ======= 4. Setup Agent relay + reporter =======
	// 通过本地用量流和 HTTP 投递给 master。
	const usageBatchMax = 100
	usageDir := t.TempDir()
	startReporter := func() *reporter.Reporter {
		stream, err := reporter.OpenUsageStream(usageDir, logger)
		require.NoError(t, err)
		uploader, err := reporter.NewUsageUploader(reporter.UploaderConfig{
			Stream:        stream,
			MasterURL:     masterTS.URL,
			AgentID:       "test-agent",
			Secret:        "test-secret",
			BatchMax:      usageBatchMax,
			BackoffMaxSec: func() int { return 1 },
			Logger:        logger,
		})
		if err != nil {
			stream.Close()
			t.Fatal(err)
		}
		rep := reporter.New(agentBus, logger, stream, uploader)
		t.Cleanup(func() {
			closeCtx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = rep.Close(closeCtx)
			<-rep.Done()
		})
		require.NoError(t, rep.Start(t.Context()))
		return rep
	}
	rep := startReporter()

	pool := upstream.NewTransportPool(100, 10, 30*time.Second, upstream.KeepaliveConfig{Idle: 15 * time.Second, Interval: 15 * time.Second, Count: 3})
	relayCfg := &config.AgentRuntimeConfig{
		Relay: config.RelayConfig{Timeout: 30},
	}
	bodyStore, err := bodypkg.NewStore(bodypkg.StoreOptions{Directory: t.TempDir()})
	if err != nil {
		t.Fatalf("new request body store: %v", err)
	}
	t.Cleanup(func() { _ = bodyStore.Close(context.Background()) })
	agentApp := agentappkg.NewDefaultAgentApplication(store, bodyStore, logger, relayCfg, pool)
	relayHandler := agentrelay.NewHandler(agentBus, agentApp, backend.NewDispatcher(agentApp), nil, nil, nil)

	// Create agent's HTTP router
	agentRouter := gin.New()
	v1 := agentRouter.Group("/v1")
	v1.Use(auth.TokenAuth(store))
	v1.POST("/chat/completions", relayHandler.Relay)

	// ======= 5. Send request through agent =======
	w := httptest.NewRecorder()
	chatReq, _ := http.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set("Authorization", "Bearer "+apiKey)
	agentRouter.ServeHTTP(w, chatReq)

	if w.Code != 200 {
		t.Fatalf("relay status = %d, body = %s", w.Code, w.Body.String())
	}

	// Verify response from mock upstream (native codec re-encodes, so id may differ)
	var chatResp map[string]any
	json.Unmarshal(w.Body.Bytes(), &chatResp)
	choices, _ := chatResp["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("unexpected response (no choices): %v", chatResp)
	}
	choice0, _ := choices[0].(map[string]any)
	msg, _ := choice0["message"].(map[string]any)
	if msg["content"] != "Hello from test!" {
		t.Errorf("unexpected response content: %v", chatResp)
	}

	// ======= 6. Master 记账后断开第一次上传，重启 agent 重发 =======
	select {
	case receipt := <-firstIngest:
		require.Equal(t, http.StatusOK, receipt.Code)
		require.Contains(t, receipt.Body.String(), `"accepted_logs":1`)
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not upload forwarded request")
	}
	var updatedUser models.User
	require.Eventually(t, func() bool {
		return srv.DB.First(&updatedUser, userID).Error == nil && updatedUser.Quota < 100000
	}, 5*time.Second, 20*time.Millisecond)
	initialCharge := updatedUser.Quota
	require.Equal(t, 1, rep.PendingCount(), "agent has not received the HTTP response")
	abort, cancelAbort := context.WithCancel(t.Context())
	cancelAbort()
	_ = rep.Close(abort)
	<-rep.Done()

	// 原凭据目录的文件流送出同一个 ID；master 确认但不再扣费。
	restarted := startReporter()
	require.Eventually(t, func() bool {
		return ingests.Load() == 2 && restarted.PendingCount() == 0
	}, 5*time.Second, 20*time.Millisecond)
	var logCount int64
	require.NoError(t, requestLogDB(t, srv).Count(&logCount).Error)
	require.EqualValues(t, 1, logCount)
	require.NoError(t, srv.DB.First(&updatedUser, userID).Error)
	require.Equal(t, initialCharge, updatedUser.Quota, "redelivery must not charge twice")

}

func TestEndToEnd_ChannelTest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, _ := zap.NewDevelopment()

	// Mock upstream that responds to both /v1/models and /v1/chat/completions
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "chat/completions") {
			json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-test", "object": "chat.completion",
				"choices": []map[string]any{{"message": map[string]string{"content": "ok"}, "index": 0, "finish_reason": "stop"}},
				"usage":   map[string]int{"prompt_tokens": 5, "completion_tokens": 1, "total_tokens": 6},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "gpt-4o"}, {"id": "gpt-3.5-turbo"}},
		})
	}))
	defer mockUpstream.Close()

	masterCfg := newTestMasterRuntimeConfig(t, "127.0.0.1:0")
	srv, err := master.New(masterCfg, logger)
	if err != nil {
		t.Fatalf("new master: %v", err)
	}
	srv.InitAdminUser("admin", "admin123")

	// Use Run() so embedded agent starts and relay routes are available
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Run() }()

	deadline := time.Now().Add(5 * time.Second)
	listenAddress, ready := srv.ListenAddress()
	for !ready && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		listenAddress, ready = srv.ListenAddress()
	}
	if !ready {
		t.Fatal("master did not start in time")
	}
	masterURL := fmt.Sprintf("http://%s", listenAddress)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	jwt := login(t, masterURL, "admin", "admin123")

	doReq := func(method, path string, body any) *http.Response {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req, _ := http.NewRequest(method, masterURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, _ := http.DefaultClient.Do(req)
		return resp
	}

	// Create user + quota for the test token
	resp := doReq("POST", "/api/admin/users", map[string]any{"username": "chtestuser", "password": "pass", "role": 1})
	var user map[string]any
	json.NewDecoder(resp.Body).Decode(&user)
	resp.Body.Close()
	userID := uint(user["id"].(float64))
	doReq("PUT", fmt.Sprintf("/api/admin/users/%d/quota", userID), map[string]any{"delta": 100000}).Body.Close()

	// Pre-create the __system_test__ token via API so it syncs to embedded agent.
	// The channel test handler uses this token internally to call the relay endpoint.
	resp = doReq("POST", "/api/admin/tokens", map[string]any{
		"user_id": userID, "name": "__system_test__",
	})
	resp.Body.Close()

	// Create channel pointing to mock
	resp = doReq("POST", "/api/admin/channels", map[string]any{
		"name": "test-ch", "type": 1, "key": "test-key", "base_url": mockUpstream.URL, "models": "gpt-4o",
	})
	var ch map[string]any
	json.NewDecoder(resp.Body).Decode(&ch)
	resp.Body.Close()
	chID := int(ch["id"].(float64))

	// Create model mapping so relay can find the channel
	doReq("POST", "/api/admin/models", map[string]any{"name": "gpt-4o", "enabled_channel_ids": []int{chID}}).Body.Close()

	// Wait for token, channel, and model to sync to embedded agent
	time.Sleep(500 * time.Millisecond)

	// Test channel connectivity
	resp = doReq("POST", fmt.Sprintf("/api/admin/channels/%d/test", chID), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("channel test status: %d", resp.StatusCode)
	}
	var testResult map[string]any
	json.NewDecoder(resp.Body).Decode(&testResult)
	resp.Body.Close()
	if testResult["success"] != true {
		t.Errorf("channel test failed: %v", testResult)
	}

	// Fetch models from upstream
	resp = doReq("POST", "/api/admin/channels/fetch-models", map[string]any{
		"base_url": mockUpstream.URL, "key": "test-key", "type": 1,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("fetch models status: %d", resp.StatusCode)
	}
	var fetchResult map[string]any
	json.NewDecoder(resp.Body).Decode(&fetchResult)
	resp.Body.Close()
	fetchedModels, _ := fetchResult["models"].([]any)
	if len(fetchedModels) != 2 {
		t.Errorf("expected 2 fetched models, got %d", len(fetchedModels))
	}

	t.Log("Channel test and fetch models passed!")
}

func TestEndToEnd_ModelSync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, _ := zap.NewDevelopment()

	masterCfg := newTestMasterRuntimeConfig(t, ":0")
	srv, err := master.New(masterCfg, logger)
	if err != nil {
		t.Fatalf("new master: %v", err)
	}
	masterTS := httptest.NewServer(srv.Router)
	defer masterTS.Close()
	srv.InitAdminUser("admin", "admin123")
	jwt := login(t, masterTS.URL, "admin", "admin123")

	doReq := func(method, path string, body any) *http.Response {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req, _ := http.NewRequest(method, masterTS.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, _ := http.DefaultClient.Do(req)
		return resp
	}

	// Create channels with overlapping models
	doReq("POST", "/api/admin/channels", map[string]any{
		"name": "ch1", "type": 1, "key": "k1", "base_url": "http://example.com", "models": "gpt-4o,gpt-3.5-turbo",
	}).Body.Close()
	doReq("POST", "/api/admin/channels", map[string]any{
		"name": "ch2", "type": 1, "key": "k2", "base_url": "http://example.com", "models": "gpt-4o,claude-3",
	}).Body.Close()

	// Sync
	resp := doReq("POST", "/api/admin/models/sync", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("sync status: %d", resp.StatusCode)
	}
	var result map[string]any
	json.NewDecoder(resp.Body).Decode(&result)
	resp.Body.Close()
	created := int(result["created"].(float64))
	if created != 3 { // gpt-4o, gpt-3.5-turbo, claude-3
		t.Errorf("expected 3 models created, got %d", created)
	}

	// Second sync should create 0
	resp = doReq("POST", "/api/admin/models/sync", nil)
	json.NewDecoder(resp.Body).Decode(&result)
	resp.Body.Close()
	if int(result["created"].(float64)) != 0 {
		t.Error("second sync should create 0")
	}
	t.Log("Model sync test passed!")
}

func TestEndToEnd_MasterEmbeddedRelay(t *testing.T) {
	for _, streamAvailable := range []bool{true, false} {
		t.Run(fmt.Sprintf("usage_stream=%t", streamAvailable), func(t *testing.T) {
			testEmbeddedRelay(t, streamAvailable)
		})
	}
}

func testEmbeddedRelay(t *testing.T, streamAvailable bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)

	// Mock upstream
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/provider" {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "generic API response")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": "emb-test", "object": "chat.completion",
			"choices": []map[string]any{{"message": map[string]string{"content": "embedded relay!"}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer mockUpstream.Close()

	masterCfg := newTestMasterRuntimeConfig(t, "127.0.0.1:0")
	masterCfg.Agent.InstanceName = "embedded"
	if !streamAvailable {
		// 实例目录里的同名文件使 JetStream 无法创建其存储目录。
		storagePath := filepath.Join(filepath.Dir(masterCfg.Agent.CredentialsFile), "usage", "embedded", "jetstream")
		require.NoError(t, os.MkdirAll(filepath.Dir(storagePath), 0o700))
		require.NoError(t, os.WriteFile(storagePath, []byte("not a directory"), 0o600))
	}
	srv, err := master.New(masterCfg, logger)
	require.NoError(t, err)
	srv.InitAdminUser("admin", "admin123")

	// 预置本地通用 API 路由和调用权限，再启动真实内嵌 agent。
	apiUser := models.User{Username: "embedded-api-user", Quota: 100_000}
	require.NoError(t, srv.DB.Create(&apiUser).Error)
	_, err = dao.NewAdminMutation(dao.NewContext(srv.App)).Billing().EnsureWallet(apiUser.ID, 100_000, 0)
	require.NoError(t, err)
	apiToken := models.Token{
		UserID:      apiUser.ID,
		Key:         "sk-" + strings.Repeat("e", 40),
		Name:        "embedded-api-token",
		ExpiredAt:   -1,
		APIRoleMode: models.APIRoleModeExplicit,
	}
	require.NoError(t, srv.DB.Create(&apiToken).Error)
	service := models.APIService{Slug: "embedded-api", Name: "Embedded API", PricePerCall: 10, Status: consts.StatusEnabled}
	require.NoError(t, srv.DB.Create(&service).Error)
	apiBackend := models.APIBackend{APIServiceID: service.ID, Name: "local"}
	require.NoError(t, srv.DB.Create(&apiBackend).Error)
	require.NoError(t, srv.DB.Create(&models.APIRoute{
		APIServiceID:   service.ID,
		BackendID:      apiBackend.ID,
		Slug:           "sample",
		Protocols:      datatypes.JSONSlice[models.APIProtocol]{models.APIProtocolHTTP},
		AllowedMethods: datatypes.JSONSlice[string]{http.MethodPost},
		UpstreamPath:   "/provider",
		Status:         consts.StatusEnabled,
	}).Error)
	require.NoError(t, srv.DB.Create(&models.APIUpstream{
		BackendID: apiBackend.ID,
		Name:      "local",
		BaseURL:   mockUpstream.URL,
		Weight:    1,
		AuthType:  models.APIUpstreamAuthNone,
		Status:    consts.StatusEnabled,
	}).Error)
	role := models.Role{Key: "embedded-api-invoke", Name: "Embedded API invoke", Status: consts.StatusEnabled}
	require.NoError(t, srv.DB.Create(&role).Error)
	permission := models.Permission{Resource: models.APIResourceService, ResourceID: service.ID, Action: models.APIPermissionInvoke}
	require.NoError(t, srv.DB.Create(&permission).Error)
	require.NoError(t, srv.DB.Create(&models.RolePermission{RoleID: role.ID, PermissionID: permission.ID}).Error)
	require.NoError(t, srv.DB.Create(&models.RoleBinding{
		PrincipalType: models.APIPrincipalToken,
		PrincipalID:   apiToken.ID,
		RoleID:        role.ID,
	}).Error)

	// Use Run() so embedded agent is started
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Run() }()

	// Wait for listener to be ready
	deadline := time.Now().Add(5 * time.Second)
	listenAddress, ready := srv.ListenAddress()
	for !ready && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		listenAddress, ready = srv.ListenAddress()
	}
	if !ready {
		t.Fatal("master did not start in time")
	}
	masterURL := fmt.Sprintf("http://%s", listenAddress)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	jwt := login(t, masterURL, "admin", "admin123")

	doReq := func(method, path string, body any) *http.Response {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req, _ := http.NewRequest(method, masterURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, _ := http.DefaultClient.Do(req)
		return resp
	}

	// Create user + quota
	resp := doReq("POST", "/api/admin/users", map[string]any{"username": "embuser", "password": "pass", "role": 1})
	var user map[string]any
	json.NewDecoder(resp.Body).Decode(&user)
	resp.Body.Close()
	userID := uint(user["id"].(float64))
	doReq("PUT", fmt.Sprintf("/api/admin/users/%d/quota", userID), map[string]any{"delta": 100000}).Body.Close()

	// Create token via API
	resp = doReq("POST", "/api/admin/tokens", map[string]any{"user_id": userID, "name": "emb-token"})
	var tokenResp map[string]any
	json.NewDecoder(resp.Body).Decode(&tokenResp)
	resp.Body.Close()
	apiKey := tokenResp["key"].(string)

	// Create channel via API
	doReq("POST", "/api/admin/channels", map[string]any{
		"name": "emb-ch", "type": 1, "key": "k", "base_url": mockUpstream.URL, "models": "gpt-4o",
	}).Body.Close()

	// Create model config via API
	doReq("POST", "/api/admin/models", map[string]any{
		"model_name": "gpt-4o", "input_price": 2.5, "output_price": 10.0,
	}).Body.Close()

	// Wait for channel/model push events to propagate via FullCache Apply.
	// Token does not need waiting: LRU apply-if-present never warms from push;
	// auth cache-miss triggers RPC (sync.fetchEntity) to load the token on demand.
	time.Sleep(200 * time.Millisecond)

	// Call master's /v1/chat/completions
	chatBody, _ := json.Marshal(map[string]any{
		"model":    "gpt-4o",
		"messages": []map[string]string{{"role": "user", "content": "test embedded"}},
	})
	chatReq, _ := http.NewRequest("POST", masterURL+"/v1/chat/completions", bytes.NewReader(chatBody))
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set("Authorization", "Bearer "+apiKey)
	chatResp, err := http.DefaultClient.Do(chatReq)
	if err != nil {
		t.Fatalf("embedded relay: %v", err)
	}
	defer chatResp.Body.Close()

	if chatResp.StatusCode != 200 {
		body, _ := io.ReadAll(chatResp.Body)
		t.Fatalf("embedded relay status %d: %s", chatResp.StatusCode, body)
	}

	var chatResult map[string]any
	json.NewDecoder(chatResp.Body).Decode(&chatResult)
	choices, _ := chatResult["choices"].([]any)
	if len(choices) == 0 {
		t.Fatal("no choices in embedded relay response")
	}

	// 文件流正常或不可写，两种转发仍返回同样的业务响应。
	require.Equal(t, "embedded relay!", choices[0].(map[string]any)["message"].(map[string]any)["content"])
	apiReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, masterURL+"/v1/api/embedded-api/sample", strings.NewReader("sample"))
	require.NoError(t, err)
	apiReq.Header.Set("Authorization", "Bearer "+apiToken.Key)
	apiResp, err := http.DefaultClient.Do(apiReq)
	require.NoError(t, err)
	defer apiResp.Body.Close()
	apiBody, err := io.ReadAll(apiResp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, apiResp.StatusCode, string(apiBody))
	require.Equal(t, "generic API response", string(apiBody))
	if !streamAvailable {
		require.Equal(t, 1, logs.FilterMessage("open usage stream failed").Len())
		require.Eventually(t, func() bool {
			return logs.FilterMessage("usage entry dropped, jetstream unavailable").Len() == 2
		}, 2*time.Second, 10*time.Millisecond)
		return
	}

	// 正常路径上，master 收到并持久化模型和通用 API 用量。
	require.Eventually(t, func() bool {
		var modelCount, apiCount int64
		logDB := requestLogDB(t, srv)
		return logDB.Count(&modelCount).Error == nil && modelCount == 1 &&
			srv.App.GetLogDB().Model(&models.APIRequestLog{}).Count(&apiCount).Error == nil && apiCount == 1
	}, 5*time.Second, 20*time.Millisecond)
}

const (
	usageMemoryAgentID = "memory-test-agent"
	usageMemorySecret  = "memory-test-secret"
	usageMemoryModel   = "gpt-4o"
	usageMemoryToken   = "sk-memory-test-forward-only"
)

// usageMemoryQueue 汇总存量和截至本次读取未收到写入确认的请求 ID。
type usageMemoryQueue struct {
	reporter.QueueSnapshot
	UnconfirmedIDs []string `json:"unconfirmed_ids"`
}

func TestUsageBacklogMemory(t *testing.T) {
	if os.Getenv("RUN_USAGE_MEMORY_TEST") != "1" {
		t.Skip("set RUN_USAGE_MEMORY_TEST=1 to run the usage backlog acceptance test")
	}
	if os.Getenv("USAGE_MEMORY_AGENT_LISTEN") != "" {
		runUsageMemoryAgent(t)
		return
	}

	// 1. 启动本地上游和真实 master，先让用量接收返回 502。
	gin.SetMode(gin.TestMode)
	var largestForward atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		largestForward.Store(max(size, largestForward.Load()))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"memory-upstream","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"forwarded"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(provider.Close)
	logger := zap.NewNop()
	masterCfg := newTestMasterRuntimeConfig(t, ":0")
	masterDir := filepath.Dir(masterCfg.Agent.CredentialsFile)
	masterCfg.Master.DBPath = filepath.Join(masterDir, "core.db")
	masterCfg.Master.LogDBPath = filepath.Join(masterDir, "log.db")
	masterSrv, err := master.New(masterCfg, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = masterSrv.Shutdown(context.Background()) })

	const initialQuota = 100_000
	payer := models.User{Username: "usage-memory-payer", Quota: initialQuota}
	forwardUser := models.User{Username: "usage-memory-forwarder", Quota: initialQuota}
	for _, row := range []any{
		&payer,
		&forwardUser,
		&models.Agent{AgentID: usageMemoryAgentID, Secret: usageMemorySecret, Status: 1},
		&models.ModelConfig{ModelName: usageMemoryModel, InputPrice: 10},
		&models.Channel{
			ChannelCore: models.ChannelCore{Name: "usage-memory-provider", Type: 1, BaseURL: provider.URL, Status: 1},
			Key:         "upstream-test", Models: usageMemoryModel,
		},
		&models.Setting{Key: "usage_strip_trace_after_attempts", Value: "30"},
		&models.Setting{Key: "usage_billing_only_after_attempts", Value: "50"},
	} {
		require.NoError(t, masterSrv.DB.Create(row).Error)
	}
	forwardToken := models.Token{UserID: forwardUser.ID, Name: "usage-memory-forward", Key: usageMemoryToken, Status: 1, ExpiredAt: -1}
	require.NoError(t, masterSrv.DB.Create(&forwardToken).Error)

	var allowUsage, loseReceipt atomic.Bool
	var denied, lostReceipts atomic.Int64
	masterHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/usage" {
			masterSrv.Router.ServeHTTP(w, r)
			return
		}
		if !allowUsage.Load() {
			denied.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		// 只在一个已记账的小批次上丢回执，再检查同一请求 ID 的补传。
		if loseReceipt.CompareAndSwap(true, false) {
			receipt := httptest.NewRecorder()
			masterSrv.Router.ServeHTTP(receipt, r)
			if receipt.Code == http.StatusOK {
				lostReceipts.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			t.Errorf("master did not accept the batch before the lost receipt: %d %s", receipt.Code, receipt.Body.String())
			w.WriteHeader(receipt.Code)
			return
		}
		masterSrv.Router.ServeHTTP(w, r)
	}))
	t.Cleanup(masterHTTP.Close)

	// 2. 启动独立 agent 子进程，逐条送入 900 KiB 用量，并在积压时探测转发。
	dir := t.TempDir()
	credentials := filepath.Join(dir, "agent_credentials.json")
	require.NoError(t, os.WriteFile(credentials, []byte(`{"agent_id":"`+usageMemoryAgentID+`","secret":"`+usageMemorySecret+`"}`), 0o600))
	legacySnapshot := filepath.Join(dir, "usage_backlog.snapshot.gz")
	require.NoError(t, os.WriteFile(legacySnapshot, []byte("invalid legacy snapshot"), 0o600))
	agentURL, agentPID, stopAgent := startUsageMemoryAgent(t, masterHTTP.URL, credentials, "memory", 300)
	client := &http.Client{Timeout: 20 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	var publishedIDs []string
	probe := func(url, id string, size int) error {
		ping, err := client.Get(url + "/ping")
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, ping.Body)
		_ = ping.Body.Close()
		if ping.StatusCode != http.StatusOK {
			return fmt.Errorf("ping returned %d", ping.StatusCode)
		}
		req, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(
			`{"model":"`+usageMemoryModel+`","messages":[{"role":"user","content":"`+strings.Repeat("a b c d e f g h ", size/16+1)+`"}]}`))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+usageMemoryToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(consts.HeaderXRequestID, id)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("forwarded")) {
			return fmt.Errorf("proxy returned %d: %s", resp.StatusCode, body)
		}
		publishedIDs = append(publishedIDs, id)
		return nil
	}
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		req, err := http.NewRequest(http.MethodGet, agentURL+"/v1/models", nil)
		if !assert.NoError(check, err) {
			return
		}
		req.Header.Set("Authorization", "Bearer "+usageMemoryToken)
		resp, err := client.Do(req)
		if !assert.NoError(check, err) {
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if assert.NoError(check, err) {
			assert.Equal(check, http.StatusOK, resp.StatusCode)
			assert.Contains(check, string(body), usageMemoryModel)
		}
	}, 20*time.Second, 200*time.Millisecond)
	require.NoError(t, probe(agentURL, "mem-proxy-start", 1))
	require.DirExists(t, filepath.Join(dir, "usage", "memory", "jetstream"))
	_, err = os.Stat(legacySnapshot)
	require.ErrorIs(t, err, os.ErrNotExist)
	queue := func(url string) (usageMemoryQueue, error) {
		resp, err := client.Get(url + "/test/usage-memory/queue")
		if err != nil {
			return usageMemoryQueue{}, err
		}
		defer resp.Body.Close()
		var snapshot usageMemoryQueue
		if resp.StatusCode != http.StatusOK {
			return snapshot, fmt.Errorf("usage queue returned %d", resp.StatusCode)
		}
		err = json.NewDecoder(resp.Body).Decode(&snapshot)
		return snapshot, err
	}
	publish := func(id, trace string) {
		t.Helper()
		body := io.MultiReader(strings.NewReader(`{"synthetic":"`), strings.NewReader(trace), strings.NewReader(`"}`))
		req, err := http.NewRequest(http.MethodPost, agentURL+"/test/usage-memory/publish", body)
		require.NoError(t, err)
		req.Header.Set("X-Test-Request-ID", id)
		req.Header.Set("X-Test-User-ID", strconv.FormatUint(uint64(payer.ID), 10))
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		publishedIDs = append(publishedIDs, id)
	}
	const payloadBytes = 900 << 10
	const firstWave = 757
	const sent = 1200
	payload := strings.Repeat("x", payloadBytes)
	for i := range sent {
		publish(fmt.Sprintf("mem-bulk-%04d", i), payload)
		time.Sleep(5 * time.Millisecond)
		if (i+1)%100 == 0 {
			require.NoError(t, probe(agentURL, fmt.Sprintf("mem-proxy-%04d", i), 1))
		}
		if i+1 == firstWave {
			snap, err := queue(agentURL)
			require.NoError(t, err)
			bytes := snap.StoreBytes + snap.RetryBytes
			require.Greater(t, bytes, 512<<20)
			pending := snap.StoreLen + snap.RetryLen + snap.Inflight
			t.Logf("first wave: %d synthetic entries, backlog=%d, bytes=%d, rejected uploads=%d, unconfirmed=%d ids=%v",
				firstWave, pending, bytes, denied.Load(), len(snap.UnconfirmedIDs), snap.UnconfirmedIDs)
			require.EqualValues(t, len(snap.UnconfirmedIDs), snap.StoreDropped, "unexpected local publish error")
			require.Zero(t, snap.RetryDropped, "no eviction before reaching capacity")
			require.GreaterOrEqual(t, pending, len(publishedIDs)-len(snap.UnconfirmedIDs))
			require.LessOrEqual(t, pending, len(publishedIDs))
			logUsageAgentMemory(t, "first wave", agentPID)
		}
	}
	logUsageAgentMemory(t, "after bulk fill", agentPID)
	publish("mem-oversized", strings.Repeat("t", 1<<20))
	require.NoError(t, probe(agentURL, "mem-proxy-large", (1<<20)+64<<10))
	require.Greater(t, largestForward.Load(), int64(1<<20))
	before, err := queue(agentURL)
	require.NoError(t, err)
	backlog := before.StoreLen + before.RetryLen + before.Inflight
	backlogBytes := before.StoreBytes + before.RetryBytes
	require.Greater(t, denied.Load(), int64(0))
	t.Logf("unconfirmed before SIGKILL: count=%d ids=%v", len(before.UnconfirmedIDs), before.UnconfirmedIDs)
	require.EqualValues(t, len(before.UnconfirmedIDs), before.StoreDropped, "unexpected local publish error")
	require.Less(t, backlog, sent)
	require.Greater(t, backlogBytes, (1<<30)-(1<<20)-1024)
	require.LessOrEqual(t, backlogBytes, 1<<30)
	t.Logf("before SIGKILL: sent=%d synthetic entries (%d payload bytes), backlog=%d, bytes=%d, largest forwarded body=%d, HTTP 502s=%d",
		sent, sent*payloadBytes, backlog, backlogBytes, largestForward.Load(), denied.Load())

	// 3. 强停并从原盘重启，先核对存量，再恢复 master。
	logUsageAgentMemory(t, "before SIGKILL", agentPID)
	stopAgent()
	restartedURL, restartedPID, _ := startUsageMemoryAgent(t, masterHTTP.URL, credentials, "memory", 300)
	var reopened usageMemoryQueue
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		var err error
		reopened, err = queue(restartedURL)
		assert.NoError(check, err)
	}, 30*time.Second, 200*time.Millisecond)
	require.Equal(t, backlog, reopened.StoreLen+reopened.RetryLen+reopened.Inflight)
	require.Equal(t, backlogBytes, reopened.StoreBytes+reopened.RetryBytes)
	loseReceipt.Store(true)
	startedDrain := time.Now()
	allowUsage.Store(true)
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		snap, err := queue(restartedURL)
		if assert.NoError(check, err) {
			assert.Zero(check, snap.StoreLen+snap.RetryLen+snap.Inflight)
		}
	}, 5*time.Minute, 500*time.Millisecond)
	drainTime := time.Since(startedDrain)
	logUsageAgentMemory(t, "after drain", restartedPID)
	require.EqualValues(t, 1, lostReceipts.Load())

	// 4. 核对容量只淘汰最老一段；此后只有明确未收到确认的 ID 才允许缺失。
	var billedIDs []string
	require.NoError(t, masterSrv.DB.Model(&models.BillingLog{}).Where("request_id LIKE ?", "mem-%").Pluck("request_id", &billedIDs).Error)
	require.Len(t, billedIDs, backlog)
	billed := make(map[string]bool, len(billedIDs))
	for _, id := range billedIDs {
		billed[id] = true
	}
	unconfirmed := make(map[string]bool, len(before.UnconfirmedIDs))
	for _, id := range before.UnconfirmedIDs {
		unconfirmed[id] = true
	}
	matched, syntheticBilled, confirmedEvicted, missingUnconfirmed := 0, 0, 0, 0
	for _, id := range publishedIDs {
		switch {
		case billed[id]:
			matched++
			if strings.HasPrefix(id, "mem-bulk-") {
				syntheticBilled++
			}
		case unconfirmed[id]:
			missingUnconfirmed++
		case matched == 0:
			confirmedEvicted++
		default:
			t.Fatalf("confirmed usage %s disappeared after the oldest retained request", id)
		}
	}
	require.Equal(t, backlog, matched, "billing rows must match submitted request IDs")
	require.Positive(t, confirmedEvicted, "capacity must evict confirmed older entries")
	require.Greater(t, syntheticBilled, 1100)

	var oversized models.RequestLog
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		assert.NoError(check, requestLogDB(t, masterSrv).Where("request_id = ?", "mem-oversized").Take(&oversized).Error)
	}, 10*time.Second, 100*time.Millisecond)
	require.EqualValues(t, 1, oversized.PromptTokens)
	require.Equal(t, models.TraceRetentionStripped, oversized.TraceRetentionStatus)
	require.False(t, oversized.HasTrace)
	var paid models.User
	require.NoError(t, masterSrv.DB.First(&paid, payer.ID).Error)
	require.EqualValues(t, initialQuota-syntheticBilled-1, paid.Quota, "same request ID should only be charged once")
	_, err = os.Stat(legacySnapshot)
	require.ErrorIs(t, err, os.ErrNotExist)
	t.Logf("restart preserved %d entries; drained in %s; synthetic delivered=%d confirmed evicted=%d missing unconfirmed=%d lost receipts=%d; unique charged=%d",
		backlog, drainTime.Round(time.Millisecond), syntheticBilled+1, confirmedEvicted, missingUnconfirmed, lostReceipts.Load(), initialQuota-paid.Quota)
}

// startUsageMemoryAgent 启动一个可强停的独立 agent 子进程。
func startUsageMemoryAgent(t *testing.T, masterURL, credentials, instance string, takeoverWait int) (string, int, func()) {
	// 1. 选回环地址，并用同一个测试二进制启动 agent 子进程。
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(executable, "-test.run", "^TestUsageBacklogMemory$", "-test.v", "-test.timeout=15m")
	cmd.Env = append(os.Environ(),
		"RUN_USAGE_MEMORY_TEST=1",
		"USAGE_MEMORY_AGENT_LISTEN="+addr,
		"USAGE_MEMORY_MASTER_URL="+masterURL,
		"USAGE_MEMORY_CREDENTIALS="+credentials,
		"USAGE_MEMORY_INSTANCE="+instance,
		"USAGE_MEMORY_TAKEOVER_WAIT="+strconv.Itoa(takeoverWait),
	)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	require.NoError(t, cmd.Start())
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	t.Cleanup(stop)
	return "http://" + addr, cmd.Process.Pid, stop
}

// logUsageAgentMemory 记录 Linux 子进程的峰值驻留内存和当前驻留内存。
func logUsageAgentMemory(t *testing.T, phase string, pid int) {
	// 1. 读取此次运行的内存统计。
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Logf("%s: process memory unavailable: %v", phase, err)
		return
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		if strings.HasPrefix(line, "VmHWM:") || strings.HasPrefix(line, "VmRSS:") {
			t.Logf("%s: %s", phase, line)
		}
	}
}

// runUsageMemoryAgent 启动真实独立 agent，并挂入仅供测试进程使用的用量入口。
func runUsageMemoryAgent(t *testing.T) {
	// 1. 用原凭据和生产路由构造 agent。
	gin.SetMode(gin.TestMode)
	wait, err := strconv.Atoi(os.Getenv("USAGE_MEMORY_TAKEOVER_WAIT"))
	require.NoError(t, err)
	cfg := &config.AgentRuntimeConfig{
		Agent: config.AgentConfig{
			InstanceName:        os.Getenv("USAGE_MEMORY_INSTANCE"),
			TakeoverWaitSeconds: wait,
			Listen:              os.Getenv("USAGE_MEMORY_AGENT_LISTEN"),
			MasterURL:           os.Getenv("USAGE_MEMORY_MASTER_URL"),
			CredentialsFile:     os.Getenv("USAGE_MEMORY_CREDENTIALS"),
		},
		Runtime: config.RuntimeConfig{ReportBufferSize: 4, ReportFlushInterval: 1},
		Relay:   config.RelayConfig{Timeout: 30},
	}
	core, logs := observer.New(zap.WarnLevel)
	srv, err := agent.New(cfg, zap.New(core))
	require.NoError(t, err)

	// 2. 合成用量沿用生产事件入口；查询由实际 Reporter 读取本地文件流。
	srv.Router.POST("/test/usage-memory/publish", func(c *gin.Context) {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
		if err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		userID, _ := strconv.ParseUint(c.GetHeader("X-Test-User-ID"), 10, 64)
		err = events.PublishUsageCompleted(c.Request.Context(), srv.Bus, protocol.UsageLogEntry{
			RequestID:    c.GetHeader("X-Test-Request-ID"),
			UserID:       uint(userID),
			ModelName:    usageMemoryModel,
			PromptTokens: 1,
			Status:       http.StatusOK,
			TraceData:    string(body),
		})
		if err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusNoContent)
	})
	srv.Router.GET("/test/usage-memory/queue", func(c *gin.Context) {
		snap, err := srv.Reporter.QueueSnapshot(c.Request.Context())
		if err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		queue := usageMemoryQueue{QueueSnapshot: snap}
		for _, entry := range logs.FilterMessage("usage entry dropped, jetstream unavailable").All() {
			var requestID string
			var err error
			for _, field := range entry.Context {
				switch field.Key {
				case "request_id":
					requestID = field.String
				case "error":
					err, _ = field.Interface.(error)
				}
			}
			if errors.Is(err, context.DeadlineExceeded) {
				queue.UnconfirmedIDs = append(queue.UnconfirmedIDs, requestID)
			} else {
				t.Errorf("local publish error for %s: %v", requestID, err)
			}
		}
		c.JSON(http.StatusOK, queue)
	})
	require.NoError(t, srv.Run())
}

func TestUsageTakeoverRollingUpdate(t *testing.T) {
	// 1. 真实 master 记下第一条用量但丢掉回执，随后暂停接收。
	gin.SetMode(gin.TestMode)
	cfg := newTestMasterRuntimeConfig(t, ":0")
	cfg.Master.DBPath = filepath.Join(t.TempDir(), "core.db")
	masterSrv, err := master.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = masterSrv.Shutdown(context.Background()) })
	payer := models.User{
		Username: "takeover-payer",
		Quota:    100,
	}
	for _, row := range []any{
		&payer,
		&models.Agent{
			AgentID: usageMemoryAgentID,
			Secret:  usageMemorySecret,
			Status:  1,
		},
		&models.ModelConfig{
			ModelName:  usageMemoryModel,
			InputPrice: 10,
		},
	} {
		require.NoError(t, masterSrv.DB.Create(row).Error)
	}
	_, err = dao.NewAdminMutation(dao.NewContext(masterSrv.App)).Billing().EnsureWallet(payer.ID, 100, 0)
	require.NoError(t, err)
	var allowUsage atomic.Bool
	var attempts, accepted atomic.Int32
	masterHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/usage" {
			masterSrv.Router.ServeHTTP(w, r)
			return
		}
		if attempts.Add(1) == 1 {
			masterSrv.Router.ServeHTTP(httptest.NewRecorder(), r)
		}
		if !allowUsage.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		receipt := httptest.NewRecorder()
		masterSrv.Router.ServeHTTP(receipt, r)
		if receipt.Code == http.StatusOK {
			var result struct {
				Accepted int32 `json:"accepted_logs"`
			}
			if err := json.Unmarshal(receipt.Body.Bytes(), &result); err != nil {
				t.Error(err)
			}
			accepted.Add(result.Accepted)
		}
		w.WriteHeader(receipt.Code)
		_, _ = w.Write(receipt.Body.Bytes())
	}))
	t.Cleanup(masterHTTP.Close)

	// 2. 新旧进程共用凭据，各自在独立的流中积压用量。
	dir := t.TempDir()
	credentials := filepath.Join(dir, "agent_credentials.json")
	require.NoError(t, os.WriteFile(credentials, []byte(`{"agent_id":"`+usageMemoryAgentID+`","secret":"`+usageMemorySecret+`"}`), 0o600))
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	waitQueue := func(url string, want int) {
		t.Helper()
		require.Eventually(t, func() bool {
			resp, err := client.Get(url + "/test/usage-memory/queue")
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			var queue usageMemoryQueue
			return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&queue) == nil &&
				queue.StoreLen+queue.RetryLen+queue.Inflight == want && queue.StoreDropped == 0
		}, 10*time.Second, 50*time.Millisecond)
	}
	publish := func(url, id string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url+"/test/usage-memory/publish", nil)
		require.NoError(t, err)
		req.Header.Set("X-Test-Request-ID", id)
		req.Header.Set("X-Test-User-ID", strconv.FormatUint(uint64(payer.ID), 10))
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
	}
	oldURL, _, killOld := startUsageMemoryAgent(t, masterHTTP.URL, credentials, "old", 300)
	waitQueue(oldURL, 0)
	publish(oldURL, "lost-receipt")
	require.Eventually(t, func() bool {
		var count int64
		return masterSrv.DB.Model(&models.BillingLog{}).Where("request_id = ?", "lost-receipt").Count(&count).Error == nil && count == 1
	}, 10*time.Second, 50*time.Millisecond)
	newURL, _, _ := startUsageMemoryAgent(t, masterHTTP.URL, credentials, "new", 2)
	waitQueue(newURL, 0)
	publish(oldURL, "old-backlog")
	publish(newURL, "new-usage")
	waitQueue(oldURL, 2)
	waitQueue(newURL, 1)
	oldDir := filepath.Join(dir, "usage", "old")
	require.DirExists(t, filepath.Join(oldDir, "jetstream"))
	require.NoDirExists(t, oldDir+".copy")

	// 3. 强停旧实例，等待新实例周期扫描、接管并排空副本。
	killOld()
	allowUsage.Store(true)
	require.Eventually(t, func() bool {
		_, originalErr := os.Stat(oldDir)
		_, copyErr := os.Stat(oldDir + ".copy")
		return os.IsNotExist(originalErr) && os.IsNotExist(copyErr)
	}, 60*time.Second, 100*time.Millisecond)
	waitQueue(newURL, 0)
	require.DirExists(t, filepath.Join(dir, "usage", "new", "jetstream"))
	require.GreaterOrEqual(t, accepted.Load(), int32(3))

	// 4. 新旧实例的三条用量都已到账，丢失回执的那条只扣一次。
	var ids []string
	require.NoError(t, masterSrv.DB.Model(&models.BillingLog{}).Where("user_id = ?", payer.ID).Pluck("request_id", &ids).Error)
	require.ElementsMatch(t, []string{"lost-receipt", "old-backlog", "new-usage"}, ids)
	balances, err := dao.NewAdminQuery(dao.NewContext(masterSrv.App)).Billing().WalletBalances([]uint{payer.ID})
	require.NoError(t, err)
	require.Equal(t, dao.WalletBalance{Remaining: 97, Used: 3}, balances[payer.ID])
}
