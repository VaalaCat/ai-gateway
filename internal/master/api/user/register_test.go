package user_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/stretchr/testify/require"
)

func TestNewUserWallet(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	require.NoError(t, srv.InitAdminUser("initial_admin", "admin-test"))
	require.NoError(t, srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"}).Error)
	response := postRegister(t, srv.Router, map[string]string{"username": "wallet_user", "email": "wallet@example.test", "password": "password-test"})
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	require.NoError(t, srv.DB.Create(&models.Setting{Key: "invite_enabled", Value: "true"}).Error)
	require.NoError(t, srv.DB.Create(&models.InviteCode{Code: "WALLET", CreatorID: 1, MaxUses: 1}).Error)
	response = postRegister(t, srv.Router, map[string]string{"username": "wallet_invited", "email": "invite@example.test", "password": "password-test", "invite_code": "WALLET"})
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	create := httptest.NewRequest(http.MethodPost, "/api/admin/users", bytes.NewBufferString(`{"username":"wallet_managed","password":"password-test","role":1}`))
	create.Header.Set("Content-Type", "application/json")
	create.Header.Set("Authorization", "Bearer "+adminToken(t, srv, 1))
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, create)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var users []models.User
	require.NoError(t, srv.DB.Order("id").Find(&users).Error)
	require.Len(t, users, 4)
	ids := make([]uint, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.ID)
	}
	balances, err := dao.NewAdminQuery(dao.NewContext(srv.App)).Billing().WalletBalances(ids)
	require.NoError(t, err)
	require.Len(t, balances, len(users))
	for _, id := range ids {
		require.Equal(t, dao.WalletBalance{}, balances[id])
	}
}

func postRegister(t *testing.T, srv interface {
	ServeHTTP(http.ResponseWriter, *http.Request)
}, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/register", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(w, req)
	return w
}

func TestRegister_WritesEmail(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})

	w := postRegister(t, srv.Router, map[string]string{
		"username": "alice", "email": "Alice@Example.com", "password": "pw1pw1pw1",
	})
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("status %d body=%s", w.Code, w.Body.String())
	}
	var u models.User
	srv.DB.Where("username = ?", "alice").First(&u)
	if u.Email != "alice@example.com" {
		t.Fatalf("expected lower-cased email stored, got %q", u.Email)
	}
}

func TestRegister_EmailTaken(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})
	srv.DB.Create(&models.User{Username: "bob", Email: "bob@example.com", Password: "x", Status: 1, GroupID: 1})

	w := postRegister(t, srv.Router, map[string]string{
		"username": "alice", "email": "BOB@example.com", "password": "pw1pw1pw1",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestRegister_BadEmail(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})

	w := postRegister(t, srv.Router, map[string]string{
		"username": "alice", "email": "not-an-email", "password": "pw1pw1pw1",
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestRegister_InviteRequired_MissingCode(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})
	srv.DB.Create(&models.Setting{Key: "invite_enabled", Value: "true"})
	w := postRegister(t, srv.Router, map[string]string{"username": "alice", "email": "a@x.com", "password": "pw1pw1pw1"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", w.Code, w.Body.String())
	}
}

func TestRegister_InviteRequired_ValidCode(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})
	srv.DB.Create(&models.Setting{Key: "invite_enabled", Value: "true"})
	srv.DB.Create(&models.InviteCode{Code: "GOOD", CreatorID: 1, MaxUses: 2, UsedCount: 0})
	w := postRegister(t, srv.Router, map[string]string{"username": "alice", "email": "a@x.com", "password": "pw1pw1pw1", "invite_code": "GOOD"})
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("expected success, got %d %s", w.Code, w.Body.String())
	}
	var ic models.InviteCode
	srv.DB.Where("code = ?", "GOOD").First(&ic)
	if ic.UsedCount != 1 {
		t.Fatalf("used_count = %d, want 1", ic.UsedCount)
	}
	var u models.User
	srv.DB.Where("username = ?", "alice").First(&u)
	var red int64
	srv.DB.Model(&models.InviteRedemption{}).Where("invitee_id = ?", u.ID).Count(&red)
	if red != 1 {
		t.Fatalf("redemption rows = %d, want 1", red)
	}
}

func TestRegister_InviteRequired_InvalidCode(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})
	srv.DB.Create(&models.Setting{Key: "invite_enabled", Value: "true"})
	w := postRegister(t, srv.Router, map[string]string{"username": "alice", "email": "a@x.com", "password": "pw1pw1pw1", "invite_code": "NOPE"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", w.Code, w.Body.String())
	}
}

func TestRegister_InviteRequired_Exhausted(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})
	srv.DB.Create(&models.Setting{Key: "invite_enabled", Value: "true"})
	srv.DB.Create(&models.InviteCode{Code: "USED", CreatorID: 1, MaxUses: 1, UsedCount: 1})
	w := postRegister(t, srv.Router, map[string]string{"username": "alice", "email": "a@x.com", "password": "pw1pw1pw1", "invite_code": "USED"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", w.Code, w.Body.String())
	}
}

func TestRegister_InviteDisabled_IgnoresCode(t *testing.T) {
	srv := setupMasterForUserAdmin(t)
	srv.DB.Create(&models.Setting{Key: "registration_enabled", Value: "true"})
	// invite_enabled 未设置 => false
	w := postRegister(t, srv.Router, map[string]string{"username": "alice", "email": "a@x.com", "password": "pw1pw1pw1", "invite_code": "WHATEVER"})
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("expected success, got %d %s", w.Code, w.Body.String())
	}
}
