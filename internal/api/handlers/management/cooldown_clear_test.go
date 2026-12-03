package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// registerCooledAuth registers a credential with a model cooling down after a quota error
func registerCooledAuth(t *testing.T, manager *coreauth.Manager, id string) string {
	t.Helper()
	next := time.Now().Add(100 * time.Hour)
	auth := &coreauth.Auth{
		ID: id, FileName: id + ".json", Provider: "claude", Status: coreauth.StatusError,
		ModelStates: map[string]*coreauth.ModelState{
			"claude-opus-test": {
				Status: coreauth.StatusError, StatusMessage: "quota exhausted", Unavailable: true, NextRetryAfter: next,
				Quota: coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: next},
			},
		},
	}
	index := auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	return index
}

func postClearCooldowns(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v8/management/routing/cooldown/clear", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req
	h.ClearCooldowns(ctx)
	return rec
}

func cooling(t *testing.T, manager *coreauth.Manager, id string) bool {
	t.Helper()
	auth, ok := manager.GetByID(id)
	if !ok {
		t.Fatalf("auth %s missing", id)
	}
	return len(coreauth.CooldownSnapshotForAuth(auth, time.Now())) > 0
}

func TestClearCooldownsOneCredential(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(nil, nil, nil)
	index := registerCooledAuth(t, manager, "clear-one-a")
	registerCooledAuth(t, manager, "clear-one-b")
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	rec := postClearCooldowns(t, h, `{"auth_index":"`+index+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var resp cooldownClearResponse
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(resp.Credentials) != 1 {
		t.Fatalf("credentials = %+v, want one", resp.Credentials)
	}
	got := resp.Credentials[0]
	if got.AuthIndex != index || got.Name != "clear-one-a.json" || got.Provider != "claude" {
		t.Fatalf("credential = %+v", got)
	}
	if len(got.Models) != 1 || got.Models[0] != "claude-opus-test" {
		t.Fatalf("models = %v, want [claude-opus-test]", got.Models)
	}
	// no quota profile is configured, so no usage read is made
	if got.QuotaRefresh != coreauth.QuotaRefreshSkipped {
		t.Fatalf("quota_refresh = %q, want skipped", got.QuotaRefresh)
	}
	if cooling(t, manager, "clear-one-a") {
		t.Fatal("the selected credential is still cooling down")
	}
	if !cooling(t, manager, "clear-one-b") {
		t.Fatal("clearing one credential cleared another")
	}
}

func TestClearCooldownsAllCredentials(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(nil, nil, nil)
	registerCooledAuth(t, manager, "clear-all-a")
	registerCooledAuth(t, manager, "clear-all-b")
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	rec := postClearCooldowns(t, h, `{"all":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var resp cooldownClearResponse
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(resp.Credentials) != 2 {
		t.Fatalf("credentials = %+v, want two", resp.Credentials)
	}
	for _, id := range []string{"clear-all-a", "clear-all-b"} {
		if cooling(t, manager, id) {
			t.Fatalf("%s is still cooling down", id)
		}
	}
}

func TestClearCooldownsRejectsAmbiguousOrUnknownTargets(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(nil, nil, nil)
	index := registerCooledAuth(t, manager, "clear-reject")
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	for _, tc := range []struct {
		body string
		want int
	}{
		{`{}`, http.StatusBadRequest},
		{`{"auth_index":"` + index + `","all":true}`, http.StatusBadRequest},
		{`{"auth_index":"no-such-index"}`, http.StatusNotFound},
		{`not json`, http.StatusBadRequest},
	} {
		if rec := postClearCooldowns(t, h, tc.body); rec.Code != tc.want {
			t.Fatalf("body %s: status = %d, want %d", tc.body, rec.Code, tc.want)
		}
	}
	if !cooling(t, manager, "clear-reject") {
		t.Fatal("a rejected request cleared a cooldown")
	}
}
