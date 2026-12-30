package cache

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/cache/entitycache"
	"github.com/VaalaCat/ai-gateway/internal/config"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/jsonrpc"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type roleSetResponseClient struct {
	mu        sync.Mutex
	responses []roleSetResponse
	calls     int
}

type roleSetResponse struct {
	result protocol.APIRoleSetFetchResult
	err    error
}

func (c *roleSetResponseClient) Call(_ context.Context, _ string, _ any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	response := c.responses[c.calls]
	c.calls++
	if response.err != nil {
		return nil, response.err
	}
	return json.Marshal(response.result)
}
func (*roleSetResponseClient) OnNotification(string, app.NotificationHandler) {}
func (*roleSetResponseClient) Notify(string, any) error                       { return nil }
func (*roleSetResponseClient) Close() error                                   { return nil }
func (*roleSetResponseClient) ReadLoop()                                      {}

func (c *roleSetResponseClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestAPIRoleSetCacheKeepsPositiveEmptyAndConfirmedMissing(t *testing.T) {
	tests := []struct {
		name     string
		response protocol.APIRoleSetFetchResult
		wantErr  error
	}{
		{name: "positive empty", response: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{}}}},
		{name: "confirmed missing", response: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: false}, wantErr: entitycache.ErrNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &roleSetResponseClient{responses: []roleSetResponse{{result: test.response}}}
			store := NewStore(client, config.AgentCacheConfig{NegativeTTLSeconds: 60})
			defer store.Close()
			for attempt := 0; attempt < 2; attempt++ {
				got, found, err := store.FindTokenAPIRoleSet(context.Background(), 7)
				if test.wantErr != nil {
					require.ErrorIs(t, err, test.wantErr)
					require.False(t, found)
					continue
				}
				require.NoError(t, err)
				require.True(t, found)
				require.NotNil(t, got.RoleIDs)
				require.Empty(t, got.RoleIDs)
			}
			require.Equal(t, 1, client.callCount())
		})
	}
}

func TestAPIRoleSetCacheRetriesUnavailableLoad(t *testing.T) {
	client := &roleSetResponseClient{responses: []roleSetResponse{
		{err: errors.New("rpc unavailable")},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{3}}}},
	}}
	store := NewStore(client, config.AgentCacheConfig{NegativeTTLSeconds: 60})
	defer store.Close()

	_, found, err := store.FindUserAPIRoleSet(context.Background(), 7)
	require.ErrorContains(t, err, "rpc unavailable")
	require.False(t, found)
	got, found, err := store.FindUserAPIRoleSet(context.Background(), 7)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint{3}, got.RoleIDs)
	require.Equal(t, 2, client.callCount())
}

func TestAPIRoleSetInvalidationClearsPositiveAndNegativeEntries(t *testing.T) {
	client := &roleSetResponseClient{responses: []roleSetResponse{
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{1}}}},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 8, Exists: false}},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{2}}}},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 8, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{3}}}},
	}}
	store := NewStore(client, config.AgentCacheConfig{NegativeTTLSeconds: 60})
	defer store.Close()

	_, _, _ = store.FindTokenAPIRoleSet(context.Background(), 7)
	_, _, _ = store.FindTokenAPIRoleSet(context.Background(), 8)
	store.DeleteTokenAPIRoleSet(7)
	store.DeleteTokenAPIRoleSet(8)
	positive, found, err := store.FindTokenAPIRoleSet(context.Background(), 7)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint{2}, positive.RoleIDs)
	formerlyMissing, found, err := store.FindTokenAPIRoleSet(context.Background(), 8)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint{3}, formerlyMissing.RoleIDs)
}

func TestControlSessionChangesKeepAPIRoleSetCaches(t *testing.T) {
	client := &roleSetResponseClient{responses: []roleSetResponse{
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{1}}}},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 8, Exists: false}},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{2}}}},
		{result: protocol.APIRoleSetFetchResult{PrincipalID: 8, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{3}}}},
	}}
	store := NewStore(client, config.AgentCacheConfig{NegativeTTLSeconds: 60})
	defer store.Close()
	store.SetUser(&protocol.SyncedUser{ID: 70, GroupID: 1})
	store.SetToken(&models.Token{ID: 80, Key: "sk-session-stable", UserID: 70, Status: 1})
	syncer := NewSyncer(store, client, eventbus.NewMemoryBus(), zap.NewNop(), time.Hour)
	oldSession := syncer.CurrentControlSession()

	userBefore, found, err := store.FindUserAPIRoleSet(context.Background(), 7)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint{1}, userBefore.RoleIDs)
	_, found, err = store.FindTokenAPIRoleSet(context.Background(), 8)
	require.ErrorIs(t, err, entitycache.ErrNotFound)
	require.False(t, found)

	newSession := syncer.BeginControlSession(client)
	require.NotNil(t, newSession)
	require.NotSame(t, oldSession, newSession)
	require.Equal(t, uint(70), store.GetToken(context.Background(), "sk-session-stable").UserID)
	user, found, err := store.FindUser(context.Background(), 70)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint(1), user.GroupID)

	userAfter, found, err := store.FindUserAPIRoleSet(context.Background(), 7)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint{1}, userAfter.RoleIDs)
	_, found, err = store.FindTokenAPIRoleSet(context.Background(), 8)
	require.ErrorIs(t, err, entitycache.ErrNotFound)
	require.False(t, found)
	require.Equal(t, 2, client.callCount())

	store.SetUserAPIRoleSet(9, &protocol.APIRoleSet{RoleIDs: []uint{9}})
	require.False(t, syncer.EndControlSession(oldSession), "stale End must not clear current-session caches")
	_, cached := store.userAPIRoleSets.Peek(9)
	require.True(t, cached)
	require.True(t, syncer.EndControlSession(newSession))
	_, cached = store.userAPIRoleSets.Peek(9)
	require.True(t, cached)
}

func TestAPIRevokeWinsOverLateRoleLoad(t *testing.T) {
	for _, background := range []bool{false, true} {
		name := "cold load"
		if background {
			name = "LRU background refresh"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			client := &apiRefreshTestClient{call: func(ctx context.Context, _ string, _ any) (json.RawMessage, error) {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{1}}})
			}}
			store := NewStore(client, config.AgentCacheConfig{})
			t.Cleanup(store.Close)
			t.Cleanup(unblock)
			var clock atomic.Int64
			clock.Store(time.Now().UnixNano())
			var err error
			store.userAPIRoleSets, err = entitycache.NewLRUCache(entitycache.Config[uint, *protocol.APIRoleSet]{
				Capacity: 8,
				Loader:   apiRoleSetLoader{store: store, client: client},
				Now:      func() time.Time { return time.Unix(0, clock.Load()) },
				Refresh: func() entitycache.RefreshConfig {
					return entitycache.RefreshConfig{RefreshAfter: time.Minute, RefreshTimeout: time.Second}
				},
				Lifecycle: store.cacheLifecycle,
			})
			require.NoError(t, err)
			syncer := NewSyncer(store, client, nil, zap.NewNop(), time.Hour)
			session := syncer.CurrentControlSession()
			if background {
				store.SetUserAPIRoleSet(7, &protocol.APIRoleSet{RoleIDs: []uint{1}})
				clock.Add(int64(time.Hour))
			}
			loadResult := make(chan bool, 1)
			go func() {
				roles, found, _ := store.FindUserAPIRoleSet(ctx, 7)
				loadResult <- found && len(roles.RoleIDs) != 0
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("旧角色查询未开始")
			}
			applied, err := syncer.ApplySyncPushForSession(session, apiPush(t, events.EntityUserAPIRoleSet, events.ActionInvalidate,
				protocol.APIRoleSetInvalidate{PrincipalID: 7}, 1))
			require.NoError(t, err)
			require.True(t, applied)
			if background {
				// 撤权后已有新查询的空结果，旧后台刷新不能覆盖它。
				store.SetUserAPIRoleSet(7, &protocol.APIRoleSet{RoleIDs: []uint{}})
			}
			unblock()
			allowed := <-loadResult
			if !background {
				require.False(t, allowed)
			}
			require.Eventually(t, func() bool { loads, refreshes := store.ResourceCounts(); return loads+refreshes == 0 }, time.Second, time.Millisecond)
			require.True(t, syncer.EndControlSession(session))
			roles, found, _ := store.FindUserAPIRoleSet(ctx, 7)
			allowed = found && len(roles.RoleIDs) != 0
			require.False(t, allowed)
		})
	}
}

func TestAPIRefreshKeepsConfirmedRevokeWhenAnotherPageFails(t *testing.T) {
	for _, exists := range []bool{false, true} {
		name := "confirmed missing"
		if exists {
			name = "empty role set"
		}
		t.Run(name, func(t *testing.T) {
			store := NewStore(nil, config.AgentCacheConfig{})
			t.Cleanup(store.Close)
			completeAPIForRefreshTest(t, store.APIIndex)
			store.SetUserAPIRoleSet(7, &protocol.APIRoleSet{RoleIDs: []uint{1}})
			client := &apiRefreshTestClient{call: func(ctx context.Context, method string, _ any) (json.RawMessage, error) {
				switch method {
				case consts.RPCSyncFullSync:
					ticker := time.NewTicker(time.Millisecond)
					defer ticker.Stop()
					for {
						if roleSet, found := store.userAPIRoleSets.Peek(7); !found || len(roleSet.RoleIDs) == 0 {
							return nil, context.DeadlineExceeded
						}
						select {
						case <-ticker.C:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
				case consts.RPCSyncFetchUserAPIRoles:
					return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: 7, Exists: exists, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{}}})
				case consts.RPCSyncFetchEntity:
					return json.Marshal(protocol.FetchEntityResponse{Found: true, Data: json.RawMessage(`{"id":7,"group_id":2}`)})
				default:
					return nil, errors.New("unexpected RPC")
				}
			}}
			syncer := NewSyncer(store, client, nil, zap.NewNop(), time.Hour)
			session := syncer.CurrentControlSession()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			require.ErrorIs(t, syncer.refreshAPIForSession(ctx, session), context.DeadlineExceeded)
			require.True(t, store.APIIndex.AllReady())
			require.Equal(t, "before", store.APIIndex.load().servicesByID[1].Slug)
			require.True(t, syncer.EndControlSession(session))
			roles, found, err := store.FindUserAPIRoleSet(ctx, 7)
			allowed := found && len(roles.RoleIDs) != 0
			require.False(t, allowed)
			require.Equal(t, exists, found)
			if exists {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, entitycache.ErrNotFound)
			}
		})
	}
}

func TestAPIRefreshTokenDisableWinsAfterCachedTokenRemoved(t *testing.T) {
	for _, evicted := range []bool{false, true} {
		name := "mode switch removed old token"
		if evicted {
			name = "LRU evicted token"
		}
		t.Run(name, func(t *testing.T) {
			store := NewStore(nil, config.AgentCacheConfig{TokenCapacity: 1})
			t.Cleanup(store.Close)
			completeAPIForRefreshTest(t, store.APIIndex)
			old := models.Token{ID: 8, Key: "eight", UserID: 7, Status: 1, APIRoleMode: models.APIRoleModeExplicit}
			store.SetToken(&old)
			store.SetTokenAPIRoleSet(8, &protocol.APIRoleSet{RoleIDs: []uint{10}})
			requested, release := make(chan struct{}), make(chan struct{})
			client := &apiRefreshTestClient{call: func(ctx context.Context, method string, args any) (json.RawMessage, error) {
				switch method {
				case consts.RPCSyncFullSync:
					if args.(protocol.FullSyncRequest).Entity == events.EntityUserGroupAPIRoleSet {
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return emptyAPIFullSyncResponse(1), nil
				case consts.RPCSyncFetchTokenAPIRoles:
					return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: 8, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{10}}})
				case consts.RPCSyncFetchEntity:
					next := old
					if !evicted {
						next.APIRoleMode = models.APIRoleModeInherit
					}
					data, err := json.Marshal(next)
					close(requested)
					if err != nil {
						return nil, err
					}
					return json.Marshal(protocol.FetchEntityResponse{Found: true, Data: data})
				default:
					return nil, errors.New("unexpected RPC")
				}
			}}
			syncer := NewSyncer(store, client, nil, zap.NewNop(), time.Hour)
			session := syncer.CurrentControlSession()
			done := make(chan error, 1)
			go func() { done <- syncer.refreshAPIForSession(t.Context(), session) }()
			select {
			case <-requested:
			case <-time.After(time.Second):
				t.Fatal("未请求令牌事实")
			}
			if evicted {
				store.SetToken(&models.Token{ID: 9, Key: "nine"})
			}
			require.Eventually(t, func() bool { _, found := store.tokenStore.primary.Peek(old.Key); return !found }, time.Second, time.Millisecond)
			disabled := old
			disabled.Status = 0
			applied, err := syncer.ApplySyncPushForSession(session, apiPush(t, events.EntityToken, events.ActionUpdate, disabled, 2))
			require.NoError(t, err)
			require.True(t, applied)
			close(release)
			_ = <-done
			require.True(t, syncer.EndControlSession(session))
			cached, found := store.tokenStore.primary.Peek(old.Key)
			require.False(t, found && cached.Status == 1, "禁用令牌不能被旧结果重新启用")
		})
	}
}

func TestAPIReconnectTokenRenameKeepsConfirmedRoleOffline(t *testing.T) {
	store := NewStore(nil, config.AgentCacheConfig{})
	t.Cleanup(store.Close)
	completeAPIForRefreshTest(t, store.APIIndex)
	token := models.Token{ID: 8, Key: "eight", Name: "before", Status: 1, APIRoleMode: models.APIRoleModeExplicit}
	store.SetToken(&token)
	store.SetTokenAPIRoleSet(8, &protocol.APIRoleSet{RoleIDs: []uint{10}})
	require.NoError(t, store.APIIndex.ReplaceRoles([]protocol.SyncedAPIRole{{ID: 10, Permissions: []protocol.APIPermissionGrant{
		{Resource: string(models.APIResourceService), ResourceID: 1, Action: string(models.APIPermissionInvoke)},
	}}}))
	started, release := make(chan struct{}), make(chan struct{})
	client := &apiRefreshTestClient{call: func(ctx context.Context, method string, _ any) (json.RawMessage, error) {
		switch method {
		case consts.RPCSyncFullSync:
			<-ctx.Done()
			return nil, context.Cause(ctx)
		case consts.RPCSyncFetchTokenAPIRoles:
			return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: 8, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{10}}})
		case consts.RPCSyncFetchEntity:
			close(started)
			select {
			case <-release:
				return nil, errors.New("transport unavailable")
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		default:
			return nil, errors.New("unexpected RPC")
		}
	}}
	syncer := NewSyncer(store, client, nil, zap.NewNop(), time.Hour)
	session := syncer.CurrentControlSession()
	done := make(chan error, 1)
	go func() { done <- syncer.refreshAPIForSession(t.Context(), session) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("未开始刷新令牌")
	}
	renamed := token
	renamed.Name = "after"
	applied, err := syncer.ApplySyncPushForSession(session, apiPush(t, events.EntityToken, events.ActionUpdate, renamed, 2))
	require.NoError(t, err)
	require.True(t, applied)
	close(release)
	require.Error(t, <-done)
	require.True(t, syncer.EndControlSession(session))
	current, found, err := store.FindTokenByID(t.Context(), token.ID)
	require.True(t, found)
	require.NoError(t, err)
	require.Equal(t, "after", current.Name)
	roles, found, err := store.FindTokenAPIRoleSet(t.Context(), token.ID)
	require.True(t, found)
	require.NoError(t, err)
	require.True(t, store.APIIndex.AllowsInvoke(roles.RoleIDs, 1, 2))
}

func TestAPIRefreshRestoresOnDemandRolesWhenOnePrincipalFails(t *testing.T) {
	ctx := t.Context()
	var failUser atomic.Bool
	failUser.Store(true)
	var failingUserRoleCalls atomic.Int32
	client := &apiRefreshTestClient{call: func(_ context.Context, method string, args any) (json.RawMessage, error) {
		switch method {
		case consts.RPCSyncFullSync:
			if args.(protocol.FullSyncRequest).Entity == events.EntityAPIRole {
				return marshalAPIFullSync([]protocol.SyncedAPIRole{{ID: 2, Permissions: []protocol.APIPermissionGrant{
					{Resource: string(models.APIResourceService), ResourceID: 1, Action: string(models.APIPermissionInvoke)},
				}}}, protocol.FullSyncResponse{
					Version: 2, BaseVersion: 2, Keyset: true, LastID: 2, SnapshotMaxID: 2,
					SnapshotContract: protocol.APIFullSyncSnapshotContractV1,
				}), nil
			}
			return emptyAPIFullSyncResponse(2), nil
		case consts.RPCSyncFetchUserAPIRoles:
			id := args.(protocol.APIRoleSetFetchRequest).PrincipalID
			if id == 7 && failUser.Load() {
				failingUserRoleCalls.Add(1)
				return nil, &jsonrpc.Error{Code: jsonrpc.ErrInternal, Message: "single-principal query failed"}
			}
			return json.Marshal(protocol.APIRoleSetFetchResult{PrincipalID: id, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{2}}})
		case consts.RPCSyncFetchEntity:
			return json.Marshal(protocol.FetchEntityResponse{Found: true, Data: json.RawMessage(`{"id":8,"key":"eight","user_id":7,"status":1,"api_role_mode":"inherit"}`)})
		default:
			return nil, errors.New("unexpected RPC")
		}
	}}
	store := NewStore(client, config.AgentCacheConfig{})
	t.Cleanup(store.Close)
	completeAPIForRefreshTest(t, store.APIIndex)
	store.SetUserAPIRoleSet(7, &protocol.APIRoleSet{RoleIDs: []uint{2}})
	store.SetToken(&models.Token{ID: 8, Key: "eight", UserID: 7, Status: 1, APIRoleMode: models.APIRoleModeInherit})
	syncer := NewSyncer(store, client, nil, zap.NewNop(), time.Hour)
	require.NoError(t, syncer.refreshAPIForSession(ctx, syncer.CurrentControlSession()))
	_, publishedRole := store.APIIndex.load().rolesByID[2]
	require.True(t, publishedRole, "五类配置已完整，应发布新一代")
	_, cached := store.userAPIRoleSets.Peek(7)
	require.False(t, cached, "失败主体不能继续用旧角色")
	roleSet, found, err := store.FindUserAPIRoleSet(ctx, 9)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, store.APIIndex.AllowsInvoke(roleSet.RoleIDs, 1, 2))
	_, found, err = store.FindUserAPIRoleSet(ctx, 7)
	require.Error(t, err)
	require.NotErrorIs(t, err, entitycache.ErrNotFound)
	require.False(t, found)
	require.EqualValues(t, 2, failingUserRoleCalls.Load())
	failUser.Store(false)
	roleSet, found, err = store.FindUserAPIRoleSet(ctx, 7)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, store.APIIndex.AllowsInvoke(roleSet.RoleIDs, 1, 2))
}

func TestAPIRefreshStopsRoleRPCsOnNetworkFailureOrDisconnect(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		name := "role RPC network failure"
		if disconnect {
			name = "session disconnected"
		}
		t.Run(name, func(t *testing.T) {
			store := NewStore(nil, config.AgentCacheConfig{})
			t.Cleanup(store.Close)
			completeAPIForRefreshTest(t, store.APIIndex)
			for id := uint(1); id <= 32; id++ {
				store.SetTokenAPIRoleSet(id, &protocol.APIRoleSet{RoleIDs: []uint{1}})
			}
			var roleCalls atomic.Int32
			firstBatch := make(chan struct{})
			failRPC := make(chan struct{})
			networkErr := errors.New("control RPC transport unavailable")
			client := &apiRefreshTestClient{call: func(ctx context.Context, method string, _ any) (json.RawMessage, error) {
				switch method {
				case consts.RPCSyncFullSync:
					<-ctx.Done()
					return nil, ctx.Err()
				case consts.RPCSyncFetchTokenAPIRoles:
					call := roleCalls.Add(1)
					if call == 8 {
						close(firstBatch)
					}
					if call == 1 {
						select {
						case <-failRPC:
							return nil, networkErr
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					<-ctx.Done()
					return nil, ctx.Err()
				default:
					return nil, errors.New("unexpected RPC")
				}
			}}
			syncer := NewSyncer(store, client, nil, zap.NewNop(), time.Hour)
			session := syncer.CurrentControlSession()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- syncer.refreshAPIForSession(ctx, session) }()
			select {
			case <-firstBatch:
			case <-time.After(time.Second):
				t.Fatal("未发出第一组角色查询")
			}
			if disconnect {
				require.True(t, syncer.EndControlSession(session))
			} else {
				close(failRPC)
			}
			select {
			case err := <-done:
				if disconnect {
					require.ErrorIs(t, err, ErrControlSessionChanged)
				} else {
					require.ErrorIs(t, err, networkErr)
				}
			case <-time.After(time.Second):
				t.Fatal("第一组失败后，刷新没有及时结束")
			}
			require.EqualValues(t, 8, roleCalls.Load())
			require.True(t, store.APIIndex.AllReady())
		})
	}
}

func TestSyncerSubscribeEventsRegistersGenericAPIPatterns(t *testing.T) {
	store := NewStore(nil, config.AgentCacheConfig{})
	store.SetUserAPIRoleSet(7, &protocol.APIRoleSet{RoleIDs: []uint{1}})
	store.SetTokenAPIRoleSet(8, &protocol.APIRoleSet{RoleIDs: []uint{2}})
	bus := eventbus.NewMemoryBus()
	syncer := NewSyncer(store, nil, bus, zap.NewNop(), 0)
	require.NoError(t, syncer.SubscribeEvents())

	pushes := []protocol.SyncPushParams{
		apiPush(t, events.EntityUserAPIRoleSet, events.ActionInvalidate, protocol.APIRoleSetInvalidate{PrincipalID: 7}, 1),
		apiPush(t, events.EntityTokenAPIRoleSet, events.ActionInvalidate, protocol.APIRoleSetInvalidate{PrincipalID: 8}, 2),
		apiPush(t, events.EntityUserGroupAPIRoleSet, events.ActionUpdate,
			protocol.APIRoleSetFetchResult{PrincipalID: 9, Exists: true, RoleSet: protocol.APIRoleSet{RoleIDs: []uint{}}}, 3),
		apiPush(t, events.EntityAPIService, events.ActionCreate, protocol.SyncedAPIService{ID: 10, Slug: "weather", Status: 1}, 4),
	}
	for _, push := range pushes {
		require.NoError(t, events.PublishSyncEvent(context.Background(), bus, push.Entity, push.Action, push))
	}

	_, userFound, userErr := store.FindUserAPIRoleSet(context.Background(), 7)
	require.NoError(t, userErr)
	require.False(t, userFound)
	_, tokenFound, tokenErr := store.FindTokenAPIRoleSet(context.Background(), 8)
	require.NoError(t, tokenErr)
	require.False(t, tokenFound)
	group := store.APIIndex.UserGroupRoleSet(9)
	require.True(t, group.Exists)
	require.NotNil(t, group.RoleSet.RoleIDs)
	require.Empty(t, group.RoleSet.RoleIDs)
	require.Equal(t, "weather", store.APIIndex.load().servicesByID[10].Slug)
}
