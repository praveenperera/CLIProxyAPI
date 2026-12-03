package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The clear-cooldowns route sits behind management auth and clears every credential's cooldown
func TestManagementV8ClearCooldownsRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "port: 8317\ndebug: false\napi-keys: [client]\nremote-management: {secret-key: test-password}\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	next := time.Now().Add(100 * time.Hour)
	auth := &coreauth.Auth{
		ID: "route-clear", Provider: "claude", Status: coreauth.StatusActive,
		ModelStates: map[string]*coreauth.ModelState{"claude-opus-test": {
			Status: coreauth.StatusError, Unavailable: true, NextRetryAfter: next,
			Quota: coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: next},
		}},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	h := management.NewHandler(cfg, path, manager)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	post := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/clear", strings.NewReader(`{"all":true}`))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
	if got, _ := manager.GetByID(auth.ID); len(coreauth.CooldownSnapshotForAuth(got, time.Now())) == 0 {
		t.Fatal("an unauthenticated request cleared the cooldown")
	}
	rec := post("test-password")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := ojson.Get(rec.Body.String(), "credentials.0.models.0").String(); got != "claude-opus-test" {
		t.Fatalf("cleared model = %q, body %s", got, rec.Body.String())
	}
	if got, _ := manager.GetByID(auth.ID); len(coreauth.CooldownSnapshotForAuth(got, time.Now())) != 0 {
		t.Fatal("the cooldown survived the clear")
	}
}
