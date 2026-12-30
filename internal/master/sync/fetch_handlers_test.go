package sync

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTokenSideIncludesBudget(t *testing.T)       { checkTokenBudget(t, false) }
func TestBudgetFailureDoesNotHideToken(t *testing.T) { checkTokenBudget(t, true) }

func checkTokenBudget(t *testing.T, unavailable bool) {
	t.Helper()
	q, m, db := setupSyncDBWithDatabase(t)
	require.NoError(t, db.AutoMigrate(&models.FundingSource{}, &models.Quota{}, &models.QuotaUsage{}))
	user := &models.User{Username: "budget-user"}
	require.NoError(t, m.User().Create(user))
	token := &models.Token{Key: "sk-budget", UserID: user.ID, Status: consts.StatusEnabled}
	require.NoError(t, m.Token().Create(token))
	require.NoError(t, m.Channel().Create(&models.Channel{ChannelCore: models.ChannelCore{Name: "budget"}, Models: "gpt-4o"}))
	require.Nil(t, m.ModelRouting().Create(&models.ModelRouting{
		Name: "budget-route", Scope: models.RoutingScopeToken, TokenID: token.ID, Enabled: true,
		Members: `[{"ref":"gpt-4o","priority":0,"weight":1}]`,
	}))
	_, err := m.Billing().EnsureWallet(user.ID, 100, 12)
	require.NoError(t, err)
	spec := billing.QuotaSpec{Metric: billing.MetricCalls, Limit: 10, Period: billing.Period{Kind: billing.PeriodLifetime}}
	for range 2 {
		require.NoError(t, m.Billing().CreateFundingSource(&models.FundingSource{UserID: user.ID}, []billing.QuotaSpec{spec}))
	}
	require.NoError(t, m.Billing().CreateQuota(&billing.Quota{OwnerType: billing.OwnerToken, OwnerID: token.ID, QuotaSpec: spec}))
	if unavailable {
		require.NoError(t, db.Migrator().DropTable(&models.QuotaUsage{}))
	}
	_, side, found, err := (tokenFetchHandler{budget: budgetLoader{application: &dbApp{db: db}}}).Fetch(t.Context(), q, token.Key)
	require.NoError(t, err)
	require.True(t, found)
	var got protocol.TokenFetchSide
	require.NoError(t, json.Unmarshal(side, &got))
	require.Equal(t, user.ID, got.User.ID)
	require.Contains(t, got.TokenRoutings.Routings, "budget-route")
	require.NotNil(t, got.Budget)
	if unavailable {
		require.Contains(t, got.Budget.Unavailable, billing.QuotaOwner{OwnerType: billing.OwnerUser, OwnerID: user.ID})
		require.Empty(t, got.Budget.Sources)
	} else {
		require.Len(t, got.Budget.Sources, 3)
		require.Len(t, got.Budget.Limits, 1)
		require.Len(t, got.Budget.Usages, 1)
	}
}

// dbApp 是测试专用的最小 AppProvider，满足 dao.AppProvider 接口。
type dbApp struct{ db *gorm.DB }

func (a *dbApp) GetCoreDB() *gorm.DB                           { return a.db }
func (a *dbApp) GetLogDB() *gorm.DB                            { return a.db }
func (a *dbApp) GetDatabaseLayoutMode() app.DatabaseLayoutMode { return app.DatabaseLayoutLegacySingle }

type fakeHandler struct {
	called bool
	found  bool
	data   json.RawMessage
}

func (h *fakeHandler) Fetch(_ context.Context, _ dao.AdminQuery, _ string) (json.RawMessage, json.RawMessage, bool, error) {
	h.called = true
	return h.data, nil, h.found, nil
}

func TestFetchRegistry_RegisterAndResolve(t *testing.T) {
	r := &FetchRegistry{handlers: map[string]FetchHandler{}}
	h := &fakeHandler{found: true, data: []byte(`{}`)}
	r.Register("test", h)

	got, ok := r.Resolve("test")
	if !ok || got != h {
		t.Fatalf("Resolve: got (%v, %v)", got, ok)
	}

	if _, ok := r.Resolve("unknown"); ok {
		t.Fatal("unknown entity must resolve as not found")
	}
}

func TestNewFetchRegistry_RegistersTokenAndUser(t *testing.T) {
	r := NewFetchRegistry(nil)
	for _, e := range []string{"token", "user", "private_channel"} {
		if _, ok := r.Resolve(e); !ok {
			t.Fatalf("entity %q should be registered by default", e)
		}
	}
}

// setupSyncDB 创建内存 SQLite DB，完成 AutoMigrate，返回 (AdminQuery, AdminMutation)。
// 不依赖 master 包，避免 import cycle。
func setupSyncDB(t *testing.T) (dao.AdminQuery, dao.AdminMutation) {
	q, m, _ := setupSyncDBWithDatabase(t)
	return q, m
}

func setupSyncDBWithDatabase(t *testing.T) (dao.AdminQuery, dao.AdminMutation, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := models.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.AutoMigrate(
		&models.APIService{}, &models.APIBackend{}, &models.APIRoute{}, &models.APIUpstream{},
		&models.Role{}, &models.Permission{}, &models.RolePermission{}, &models.RoleBinding{},
	); err != nil {
		t.Fatalf("migrate generic API fixtures: %v", err)
	}
	if err := models.SeedDefaultUserGroup(db); err != nil {
		t.Fatalf("seed: %v", err)
	}
	app := &dbApp{db: db}
	ctx := dao.NewContext(app)
	return dao.NewAdminQuery(ctx), dao.NewAdminMutation(ctx), db
}

func TestTokenFetchHandler_Found_IncludesSyncedUser(t *testing.T) {
	q, m := setupSyncDB(t)

	if err := m.User().Create(&models.User{
		Username: "alice", Password: "x", GroupID: 7, Status: consts.StatusEnabled,
	}); err != nil {
		t.Fatal(err)
	}
	user, _ := q.User().GetByUsername("alice")
	tok := &models.Token{Key: "sk-fetch-test", UserID: user.ID, Status: consts.StatusEnabled, Name: "t1"}
	if err := m.Token().Create(tok); err != nil {
		t.Fatal(err)
	}
	if err := m.Channel().Create(&models.Channel{
		ChannelCore: models.ChannelCore{Name: "routing-model", Status: consts.StatusEnabled},
		Models:      "gpt-4o",
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.ModelRouting().Create(&models.ModelRouting{
		Name: "smart", Scope: models.RoutingScopeToken, TokenID: tok.ID, Enabled: true,
		Members: `[{"ref":"gpt-4o","priority":0,"weight":1}]`,
	}); err != nil {
		t.Fatal(err)
	}

	data, side, found, err := tokenFetchHandler{}.Fetch(context.Background(), q, "sk-fetch-test")
	if err != nil {
		t.Fatalf("Fetch err: %v", err)
	}
	if !found {
		t.Fatal("expected Found=true")
	}

	var got models.Token
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal token: %v", err)
	}
	if got.Key != "sk-fetch-test" {
		t.Fatalf("token Key mismatch: %q", got.Key)
	}

	if len(side) == 0 {
		t.Fatal("expected Side payload with SyncedUser")
	}
	var tokenSide protocol.TokenFetchSide
	if err := json.Unmarshal(side, &tokenSide); err != nil {
		t.Fatalf("unmarshal side: %v", err)
	}
	if tokenSide.SchemaVersion != protocol.TokenFetchSideSchemaV1 {
		t.Fatalf("schema version = %d", tokenSide.SchemaVersion)
	}
	if tokenSide.User == nil || tokenSide.User.ID != user.ID || tokenSide.User.GroupID != 7 {
		t.Fatalf("SyncedUser mismatch: %+v", tokenSide.User)
	}
	if tokenSide.TokenRoutings == nil || tokenSide.TokenRoutings.Routings["smart"] == nil {
		t.Fatalf("token routing side mismatch: %+v", tokenSide.TokenRoutings)
	}
}

func TestTokenFetchHandler_NotFound(t *testing.T) {
	q, _ := setupSyncDB(t)
	data, side, found, err := tokenFetchHandler{}.Fetch(context.Background(), q, "sk-unknown")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if found || data != nil || side != nil {
		t.Fatalf("expected not-found empty, got found=%v data=%s side=%s", found, data, side)
	}
}

func TestTokenFetchHandler_GroupIDZeroNormalizedToDefault(t *testing.T) {
	q, m := setupSyncDB(t)
	if err := m.User().Create(&models.User{
		Username: "carol", Password: "x", GroupID: 0, Status: consts.StatusEnabled,
	}); err != nil {
		t.Fatal(err)
	}
	user, _ := q.User().GetByUsername("carol")
	if err := m.Token().Create(&models.Token{
		Key: "sk-zero-group", UserID: user.ID, Status: consts.StatusEnabled, Name: "t-zero",
	}); err != nil {
		t.Fatal(err)
	}

	_, side, found, err := tokenFetchHandler{}.Fetch(context.Background(), q, "sk-zero-group")
	if err != nil || !found {
		t.Fatalf("Fetch err=%v found=%v", err, found)
	}
	var tokenSide protocol.TokenFetchSide
	if err := json.Unmarshal(side, &tokenSide); err != nil {
		t.Fatal(err)
	}
	if tokenSide.User == nil || tokenSide.User.GroupID != 1 {
		t.Fatalf("GroupID=0 should normalize to 1 (default group), got %+v", tokenSide.User)
	}
}

func TestTokenFetchHandler_SystemTokenDoesNotRequireOwner(t *testing.T) {
	q, m := setupSyncDB(t)
	for _, test := range []struct {
		name string
		mode models.APIRoleMode
	}{
		{name: "inherit", mode: models.APIRoleModeInherit},
		{name: "explicit", mode: models.APIRoleModeExplicit},
	} {
		t.Run(test.name, func(t *testing.T) {
			token := &models.Token{
				Key: "sk-system-" + test.name, UserID: 0, Status: consts.StatusEnabled,
				Name: "system-" + test.name, APIRoleMode: test.mode,
			}
			if err := m.Token().Create(token); err != nil {
				t.Fatal(err)
			}

			data, side, found, err := tokenFetchHandler{}.Fetch(context.Background(), q, token.Key)
			if err != nil || !found {
				t.Fatalf("Fetch err=%v found=%v", err, found)
			}
			var got models.Token
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.ID != token.ID || got.UserID != 0 {
				t.Fatalf("token mismatch: %+v", got)
			}
			var tokenSide protocol.TokenFetchSide
			if err := json.Unmarshal(side, &tokenSide); err != nil {
				t.Fatal(err)
			}
			if tokenSide.User != nil {
				t.Fatalf("system token must not require owner facts: %+v", tokenSide)
			}
			if tokenSide.TokenRoutings == nil {
				t.Fatal("system token must include token routings")
			}
		})
	}
}

func TestTokenRoutingsFetchHandler_EmptyAndInvalidKeys(t *testing.T) {
	q, m := setupSyncDB(t)
	token := &models.Token{Key: "sk-routing-empty", UserID: 1, Status: consts.StatusEnabled, Name: "empty"}
	if err := m.Token().Create(token); err != nil {
		t.Fatal(err)
	}
	data, _, found, err := tokenRoutingsFetchHandler{}.Fetch(context.Background(), q, strconv.FormatUint(uint64(token.ID), 10))
	if err != nil || !found {
		t.Fatalf("Fetch err=%v found=%v", err, found)
	}
	var got protocol.TokenRoutingMap
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Routings) != 0 {
		t.Fatalf("empty token routing map = %+v", got.Routings)
	}
	for _, key := range []string{"bad", "0", "999999"} {
		_, _, found, err := tokenRoutingsFetchHandler{}.Fetch(context.Background(), q, key)
		if err != nil || found {
			t.Fatalf("key %q: err=%v found=%v", key, err, found)
		}
	}
}

func TestUserFetchHandler_FoundReturnsSyncedUser(t *testing.T) {
	q, m := setupSyncDB(t)
	if err := m.User().Create(&models.User{
		Username: "bob", Password: "x", GroupID: 9, Status: consts.StatusEnabled,
	}); err != nil {
		t.Fatal(err)
	}
	user, _ := q.User().GetByUsername("bob")

	data, side, found, err := userFetchHandler{}.Fetch(context.Background(), q,
		strconv.FormatUint(uint64(user.ID), 10))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !found {
		t.Fatal("expected Found=true")
	}
	if len(side) != 0 {
		t.Fatal("user fetch should not include Side payload")
	}

	var su protocol.SyncedUser
	if err := json.Unmarshal(data, &su); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if su.ID != user.ID || su.GroupID != 9 {
		t.Fatalf("SyncedUser mismatch: %+v", su)
	}
}

func TestUserFetchHandler_BadKey(t *testing.T) {
	q, _ := setupSyncDB(t)
	_, _, found, err := userFetchHandler{}.Fetch(context.Background(), q, "not-a-number")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if found {
		t.Fatal("invalid key should be Found=false")
	}
}

func TestUserFetchHandler_NotFound(t *testing.T) {
	q, _ := setupSyncDB(t)
	_, _, found, _ := userFetchHandler{}.Fetch(context.Background(), q, "999999")
	if found {
		t.Fatal("unknown user id should be Found=false")
	}
}

func TestUserFetchHandler_GroupIDZeroNormalizes(t *testing.T) {
	q, m := setupSyncDB(t)
	if err := m.User().Create(&models.User{
		Username: "dave", Password: "x", GroupID: 0, Status: consts.StatusEnabled,
	}); err != nil {
		t.Fatal(err)
	}
	user, _ := q.User().GetByUsername("dave")
	data, _, found, err := userFetchHandler{}.Fetch(context.Background(), q,
		strconv.FormatUint(uint64(user.ID), 10))
	if err != nil || !found {
		t.Fatalf("Fetch err=%v found=%v", err, found)
	}
	var su protocol.SyncedUser
	if err := json.Unmarshal(data, &su); err != nil {
		t.Fatal(err)
	}
	if su.GroupID != 1 {
		t.Fatalf("GroupID=0 should normalize to 1, got %d", su.GroupID)
	}
}
