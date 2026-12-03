package claude

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestClaudeCodeMixedCooldown(t *testing.T) {
	const model = "claude-mixed-cooldown"
	for _, tc := range []struct {
		name      string
		userAgent string
		quota     bool
		delay     time.Duration
		wantReset bool
	}{
		{"quota and sign-in", "claude-cli/2.1.354", true, 2 * time.Hour, true},
		{"overload and sign-in", "claude-cli/2.1.354", false, 2 * time.Hour, false},
		{"other client", "anthropic-sdk/1", true, 2 * time.Hour, false},
		{"brief quota and sign-in", "claude-cli/2.1.354", true, 30 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := coreauth.NewSessionAffinitySelector(coreauth.NewOrderedSelector(nil))
			t.Cleanup(selector.Stop)
			manager := coreauth.NewManager(nil, selector, nil)
			manager.RegisterExecutor(&cooldownClaudeTestExecutor{})
			next := time.Now().Add(tc.delay)
			limited := &coreauth.Auth{
				ID: "limited", Provider: "claude", Status: coreauth.StatusActive, Unavailable: true, NextRetryAfter: next,
				LastError: &coreauth.Error{Code: "overloaded_error", Message: "overloaded", HTTPStatus: http.StatusServiceUnavailable},
			}
			if tc.quota {
				limited.Quota = coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: next}
				limited.LastError = &coreauth.Error{Code: "rate_limit_error", Message: "quota exceeded", HTTPStatus: http.StatusTooManyRequests}
			}
			expired := &coreauth.Auth{
				ID: "expired", Provider: "claude", Status: coreauth.StatusError, Unavailable: true, RequiresSignIn: true,
				LastError: &coreauth.Error{Code: "unauthorized", Message: "refresh token invalid", HTTPStatus: http.StatusUnauthorized},
			}
			reg := registry.GetGlobalRegistry()
			for _, a := range []*coreauth.Auth{expired, limited} {
				if _, err := manager.Register(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				reg.RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(a.ID) })
			}
			handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)
			for _, stream := range []bool{true, false} {
				body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(stream) + `}`
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set("User-Agent", tc.userAgent)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				message := ojson.GetBytes(rec.Body.Bytes(), "error.message").String()
				if rec.Code != http.StatusServiceUnavailable || message == "" {
					t.Fatalf("stream=%v: status %d, body %s", stream, rec.Code, rec.Body.String())
				}
				seconds, err := strconv.Atoi(rec.Header().Get("Retry-After"))
				if err != nil || seconds <= 0 || seconds > int(tc.delay.Seconds()) {
					t.Fatalf("stream=%v: expected a local retry deadline, got %v", stream, rec.Header())
				}
				if tc.wantReset {
					reset := (time.Duration(seconds) * time.Second).String()
					if !t3CodeGatewayLimitPattern.MatchString("API Error: 503 "+message) || !strings.Contains(message, "sign in") || !strings.Contains(message, "reset after "+reset) || rec.Header().Get("X-Should-Retry") != "false" {
						t.Errorf("stream=%v: missing reset or sign-in advice: %s (%v)", stream, message, rec.Header())
					}
				} else if !strings.Contains(message, "auth_unavailable") || strings.Contains(message, "reset after") {
					t.Errorf("stream=%v: expected unchanged availability error, got %s", stream, message)
				}
			}
		})
	}
}
