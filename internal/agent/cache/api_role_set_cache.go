package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/cache/entitycache"
	"github.com/VaalaCat/ai-gateway/internal/agent/cache/loaders"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/jsonrpc"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/sourcegraph/conc/pool"
)

var errAPIPermissionsChanged = errors.New("API permissions changed during refresh")

type cachedAPIPrincipal struct {
	id         uint
	token      bool
	previous   *protocol.APIRoleSet
	refreshed  *protocol.APIRoleSet
	unverified bool
}

type cachedAPIToken struct {
	previous   *models.Token
	refreshed  *models.Token
	unverified bool
}

type apiPermissionRefresh struct {
	invalidations uint64
	principals    []cachedAPIPrincipal
	tokens        []cachedAPIToken
	users         []*protocol.SyncedUser
}

type apiRoleSetLoader struct {
	store  *Store
	client app.WSClient
	token  bool
}

// Load 从当前控制会话拉取主体角色。
func (l apiRoleSetLoader) Load(ctx context.Context, id uint) (*protocol.APIRoleSet, error) {
	// 1. 借用本轮控制会话的客户端，脱机时返回不可用。
	l.store.apiPermissionMu.RLock()
	client := l.client
	session := l.store.apiRoleSession
	managed := l.store.apiRoleSessionManaged
	paused := l.store.apiRoleLoadsPaused
	l.store.apiPermissionMu.RUnlock()
	if paused {
		return nil, ErrAPICacheNotReady
	}
	if managed {
		if session == nil {
			return nil, ErrControlSessionChanged
		}
		client = session.client
		callCtx, cancel := context.WithCancelCause(ctx)
		stop := context.AfterFunc(session.ctx, func() { cancel(ErrControlSessionChanged) })
		defer stop()
		defer cancel(nil)
		ctx = callCtx
	}
	return loaders.FetchAPIRoleSet(ctx, client, l.token, id)
}

// setAPIRoleSession 交接角色加载使用的控制会话。
func (s *Store) setAPIRoleSession(session *ControlSession) {
	// 1. 作废上一会话的角色加载，保留现有条目。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	s.userAPIRoleSets.FenceLoads()
	s.tokenAPIRoleSets.FenceLoads()
	s.apiRoleSession = session
	s.apiRoleSessionManaged = true
	s.apiRoleLoadsPaused = session != nil && s.APIIndex.AllReady()
}

// pauseAPIRoleLoads 暂停普通角色查询，保留现有角色供请求使用。
func (s *Store) pauseAPIRoleLoads() {
	// 1. 作废先前查询；成组发布后恢复按需查询。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	s.apiRoleLoadsPaused = true
	s.userAPIRoleSets.FenceLoads()
	s.tokenAPIRoleSets.FenceLoads()
}

// APIPermissionGeneration 返回当前成组发布及显式失效的代号。
func (s *Store) APIPermissionGeneration() uint64 {
	// 1. 读取代号；读者在读取前后比较同一代。
	s.apiPermissionMu.RLock()
	defer s.apiPermissionMu.RUnlock()
	return s.APIIndex.permissionRevision()
}

// cachedAPIPrincipals 枚举已缓存的角色主体和关联令牌。
func (s *Store) cachedAPIPrincipals() apiPermissionRefresh {
	// 1. 收集正向缓存的用户和令牌角色；只核验与权限有关的令牌。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	refresh := apiPermissionRefresh{invalidations: s.apiPermissionInvalidations}
	userIDs, tokenIDs := make(map[uint]bool), make(map[uint]bool)
	s.userAPIRoleSets.Range(func(id uint, roles *protocol.APIRoleSet) bool {
		userIDs[id] = true
		refresh.principals = append(refresh.principals, cachedAPIPrincipal{id: id, previous: roles})
		return true
	})
	s.tokenAPIRoleSets.Range(func(id uint, roles *protocol.APIRoleSet) bool {
		tokenIDs[id] = true
		refresh.principals = append(refresh.principals, cachedAPIPrincipal{id: id, token: true, previous: roles})
		return true
	})
	s.apiRefreshingTokenIDs = make(map[uint]struct{})
	s.tokenStore.primary.Range(func(_ string, token *models.Token) bool {
		if tokenIDs[token.ID] || (token.APIRoleMode == models.APIRoleModeInherit && userIDs[token.UserID]) {
			refresh.tokens = append(refresh.tokens, cachedAPIToken{previous: token})
			s.apiRefreshingTokenIDs[token.ID] = struct{}{}
		}
		return true
	})
	return refresh
}

// endAPIPermissionRefresh 清理本轮登记的令牌。
func (s *Store) endAPIPermissionRefresh() {
	// 1. 后续事件只检查正常缓存。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	s.apiRefreshingTokenIDs = nil
}

// isAPIPrincipalRPCError 是否是 Master 已回复的单主体查询错误？
func isAPIPrincipalRPCError(err error) bool {
	// 1. 仅隔离 Master 明确回复的内部错误；网络错误仍中止本轮。
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.ErrInternal
}

// refreshAPIRoleSets 核验缓存内的主体与关联令牌，并立即处理确认过的撤权。
func (s *Syncer) refreshAPIRoleSets(ctx context.Context, session *ControlSession, refresh *apiPermissionRefresh) error {
	// 1. 限制并发拉取角色、有效性及授权模式。
	workers := pool.New().WithMaxGoroutines(8).WithContext(ctx).WithCancelOnError()
	refresh.users = make([]*protocol.SyncedUser, len(refresh.principals))
	for i := range refresh.principals {
		if ctx.Err() != nil {
			break
		}
		workers.Go(func(callCtx context.Context) error {
			if err := context.Cause(callCtx); err != nil {
				return err
			}
			principal := &refresh.principals[i]
			roles, err := loaders.FetchAPIRoleSet(callCtx, session.client, principal.token, principal.id)
			if isAPIPrincipalRPCError(err) {
				principal.unverified = true
				return nil
			}
			if err != nil && !errors.Is(err, entitycache.ErrNotFound) {
				return err
			}
			principal.refreshed = roles
			if err := s.withCurrentControlSession(session, func() error {
				s.Store.narrowAPIRoleSet(principal)
				return nil
			}); err != nil || principal.token || roles == nil {
				return err
			}
			if err := context.Cause(callCtx); err != nil {
				return err
			}
			user, err := (&loaders.UserLoader{Client: session.client}).Load(callCtx, principal.id)
			if isAPIPrincipalRPCError(err) {
				principal.unverified = true
				return nil
			}
			if errors.Is(err, entitycache.ErrNotFound) {
				principal.refreshed = nil
				return s.withCurrentControlSession(session, func() error {
					s.Store.narrowAPIRoleSet(principal)
					return nil
				})
			}
			if err != nil {
				return err
			}
			if user.ID != principal.id {
				return fmt.Errorf("API refresh user mismatch: got %d, want %d", user.ID, principal.id)
			}
			refresh.users[i] = user
			return nil
		})
	}
	for i := range refresh.tokens {
		if ctx.Err() != nil {
			break
		}
		workers.Go(func(callCtx context.Context) error {
			if err := context.Cause(callCtx); err != nil {
				return err
			}
			entry := &refresh.tokens[i]
			previous := entry.previous
			token, err := (&loaders.TokenLoader{Client: session.client}).Load(callCtx, previous.Key)
			if isAPIPrincipalRPCError(err) {
				entry.unverified = true
				return nil
			}
			if err != nil && !errors.Is(err, entitycache.ErrNotFound) {
				return err
			}
			if token != nil && (token.ID != previous.ID || token.Key != previous.Key) {
				return errors.New("API refresh token identity mismatch")
			}
			if token == nil || token.UserID != previous.UserID || token.APIRoleMode != previous.APIRoleMode ||
				token.Status != consts.StatusEnabled || (token.ExpiredAt > 0 && token.ExpiredAt < time.Now().Unix()) {
				if err := s.withCurrentControlSession(session, func() error {
					s.Store.restrictAPIToken(previous, token)
					return nil
				}); err != nil {
					return err
				}
			}
			entry.refreshed = token
			return nil
		})
	}
	return workers.Wait()
}

// narrowAPIRoleSet 立即移除本轮确认已撤销的角色；新角色等成组发布。
func (s *Store) narrowAPIRoleSet(principal *cachedAPIPrincipal) {
	// 1. 核对当前条目仍是本次查询的条目。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	roles := s.userAPIRoleSets
	if principal.token {
		roles = s.tokenAPIRoleSets
	}
	current, found := roles.Peek(principal.id)
	if !found || current != principal.previous {
		return
	}
	// 2. 分别保存已不存在的主体和移除角色后的集合。
	if principal.refreshed == nil {
		roles.SetMissing(principal.id)
		if !principal.token {
			s.users.Delete(principal.id)
		}
		s.APIIndex.advancePermissionRevision()
		return
	}
	kept := make([]uint, 0, len(current.RoleIDs))
	for _, id := range current.RoleIDs {
		if slices.Contains(principal.refreshed.RoleIDs, id) {
			kept = append(kept, id)
		}
	}
	if len(kept) != len(current.RoleIDs) {
		narrowed := &protocol.APIRoleSet{RoleIDs: kept}
		roles.Set(principal.id, narrowed)
		principal.previous = narrowed
		s.APIIndex.advancePermissionRevision()
	}
}

// restrictAPIToken 立即使已失效或授权模式已变化的旧令牌退出认证缓存。
func (s *Store) restrictAPIToken(previous, token *models.Token) {
	// 1. 核对失效记录，再撤下旧令牌或写入禁用状态。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	if current, ok := s.tokenStore.primary.Peek(previous.Key); !ok || current != previous {
		return
	}
	if token == nil || token.UserID != previous.UserID || token.APIRoleMode != previous.APIRoleMode {
		s.tokenStore.Delete(previous.Key)
		s.tokenAPIRoleSets.SetMissing(previous.ID)
		if token != nil && token.APIRoleMode == models.APIRoleModeInherit {
			s.userAPIRoleSets.Delete(token.UserID)
		}
	} else {
		s.tokenStore.Set(token)
	}
	s.APIIndex.advancePermissionRevision()
}

// publishAPIPermissions 成组发布配置、主体和令牌，不沿用本轮未核验的角色。
func (s *Store) publishAPIPermissions(next *APIIndex, refresh *apiPermissionRefresh) error {
	// 1. 核对刷新起点后没有接收到新的主体失效。
	s.apiPermissionMu.Lock()
	defer s.apiPermissionMu.Unlock()
	if s.apiPermissionInvalidations != refresh.invalidations {
		return errAPIPermissionsChanged
	}
	if err := s.APIIndex.ReplaceComplete(next); err != nil {
		return err
	}
	// 2. 作废未核验的角色和在途加载，再写入本轮角色及认证事实。
	s.userAPIRoleSets.Clear()
	s.tokenAPIRoleSets.Clear()
	for _, principal := range refresh.principals {
		if principal.unverified {
			if !principal.token {
				s.users.Delete(principal.id)
			}
			continue
		}
		roles := s.userAPIRoleSets
		if principal.token {
			roles = s.tokenAPIRoleSets
		}
		if principal.refreshed == nil {
			roles.SetMissing(principal.id)
		} else {
			roles.Set(principal.id, principal.refreshed)
		}
	}
	for _, entry := range refresh.tokens {
		if entry.unverified {
			s.tokenStore.Delete(entry.previous.Key)
			s.tokenAPIRoleSets.Delete(entry.previous.ID)
		} else if entry.refreshed != nil {
			s.tokenStore.Set(entry.refreshed)
		}
	}
	for _, user := range refresh.users {
		if user != nil {
			s.users.Set(user.ID, user)
		}
	}
	s.apiRoleLoadsPaused = false
	return nil
}

func (s *Store) registerAPIRoleSetInvalidationHandlers() {
	s.syncHandlers = map[string]func(string, []byte){
		events.EntityUserAPIRoleSet:  s.invalidateUserAPIRoleSet,
		events.EntityTokenAPIRoleSet: s.invalidateTokenAPIRoleSet,
	}
}

func (s *Store) invalidateUserAPIRoleSet(action string, data []byte) {
	if action != events.ActionInvalidate {
		return
	}
	var payload protocol.APIRoleSetInvalidate
	if json.Unmarshal(data, &payload) == nil {
		s.DeleteUserAPIRoleSet(payload.PrincipalID)
	}
}

func (s *Store) invalidateTokenAPIRoleSet(action string, data []byte) {
	if action != events.ActionInvalidate {
		return
	}
	var payload protocol.APIRoleSetInvalidate
	if json.Unmarshal(data, &payload) == nil {
		s.DeleteTokenAPIRoleSet(payload.PrincipalID)
	}
}
