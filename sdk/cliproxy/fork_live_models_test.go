package cliproxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestForkAccountsAndRoutes(t *testing.T) {
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	s.cfg.ProxyURL = "http://proxy.example"
	for _, provider := range []string{"claude", "xai"} {
		for _, a := range []*coreauth.Auth{
			{ID: "a", Metadata: map[string]any{"access_token": " test ", "auth_kind": "oauth", "base_url": xai.DefaultAPIBaseURL}},
			{ID: "b", ProxyURL: " direct ", Attributes: map[string]string{"api_key": " key ", "base_url": "https://custom.example/v1/"}},
			{ID: "disabled", Disabled: true},
			{ID: "error", Status: coreauth.StatusError},
			{ID: "unavailable", Unavailable: true},
			{ID: "expired", Metadata: map[string]any{"expired": "2000-01-01T00:00:00Z", "access_token": "old"}},
			{ID: "empty", Metadata: map[string]any{"access_token": " "}},
		} {
			a.ID = provider + a.ID
			a.Provider = provider
			if a.Metadata == nil {
				a.Metadata = map[string]any{"access_token": "ignored"}
			}
			if _, err := s.coreManager.Register(t.Context(), a); err != nil {
				t.Fatal(err)
			}
		}
		accounts := s.forkCatalogAccounts(provider)
		if len(accounts) != 2 || accounts[0].Token != "test" || accounts[0].ProxyURL != s.cfg.ProxyURL ||
			accounts[1].Token != "key" || accounts[1].ProxyURL != "direct" || accounts[1].Route.BaseURL != "https://custom.example/v1" ||
			accounts[0].ClientVersion == "" {
			t.Fatalf("wrong %s account selection, got %d accounts", provider, len(accounts))
		}
		if provider == "claude" && (accounts[0].Route.Mode != registry.ClaudeOAuth ||
			accounts[0].Route.BaseURL != "https://api.anthropic.com/v1" || accounts[1].Route.Mode != registry.ClaudeKey) {
			t.Fatal("wrong Claude routes")
		}
		if provider == "xai" && (accounts[0].Route.Mode != registry.XAIChatProxy ||
			accounts[0].Route.BaseURL != xai.CLIChatProxyBaseURL || accounts[1].Route.Mode != registry.XAIKey) {
			t.Fatal("wrong xAI routes")
		}
	}
	a := &coreauth.Auth{ID: "one", Provider: "xai", Metadata: map[string]any{"auth_kind": "oauth", "using_api": true}}
	if route := forkCatalogRoute(a); route.BaseURL != xai.DefaultAPIBaseURL || route.Mode != registry.XAIOAuth {
		t.Fatal("ignored using_api")
	}
	a.Attributes = map[string]string{"base_url": "https://custom.example/v1/"}
	if route := forkCatalogRoute(a); route.BaseURL != "https://custom.example/v1" || route.Mode != registry.XAIConfiguredAPI {
		t.Fatal("ignored configured API endpoint")
	}
	a.Attributes = map[string]string{"using_api": "false"}
	if route := forkCatalogRoute(a); route.BaseURL != xai.CLIChatProxyBaseURL || route.Mode != registry.XAIChatProxy {
		t.Fatal("ignored attribute override")
	}
}

type forkTransport func(*http.Request) (*http.Response, error)

func (f forkTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestForkAuthRefreshAndRegistration(t *testing.T) {
	t.Setenv("CLIPROXY_EXTRA_MODELS_DIR", t.TempDir())
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	s.cfg.ForceModelPrefix = true
	s.cfg.ClaudeKey = []config.ClaudeKey{{
		APIKey:         "key",
		Models:         []config.ClaudeModel{{Name: "one", Alias: "allowed"}, {Name: "two", Alias: "blocked"}},
		ExcludedModels: []string{"blocked"},
	}}
	s.cfg.XAIKey = []config.XAIKey{{
		APIKey:         "xkey",
		Models:         []config.XAIModel{{Name: "grok-one", Alias: "grok-allowed"}, {Name: "grok-two", Alias: "grok-blocked"}},
		ExcludedModels: []string{"grok-blocked"},
	}}
	reg := GlobalModelRegistry()
	for _, a := range []*coreauth.Auth{
		{ID: "fork-max", Provider: "claude", Prefix: "avencera", Metadata: map[string]any{"access_token": "max"}},
		{ID: "fork-pro", Provider: "claude", Prefix: "gmail", Metadata: map[string]any{"access_token": "pro"}},
		{ID: "fork-cli", Provider: "xai", Metadata: map[string]any{"access_token": "cli", "auth_kind": "oauth"}},
		{ID: "fork-api", Provider: "xai", Metadata: map[string]any{"access_token": "api", "auth_kind": "oauth", "using_api": true}},
		{ID: "fork-ck", Provider: "claude", Attributes: map[string]string{"api_key": "key"}},
		{ID: "fork-xk", Provider: "xai", Attributes: map[string]string{"api_key": "xkey"}},
	} {
		a.Status = coreauth.StatusActive
		if _, err := s.coreManager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	}
	original := http.DefaultTransport
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"data":[{"id":"ignored"}]}`
		switch r.Header.Get("Authorization") {
		case "Bearer max":
			body = `{"data":[{"id":"claude-new"},{"id":"claude-max-only"}]}`
		case "Bearer pro":
			body = `{"data":[{"id":"claude-new"}]}`
		case "Bearer cli":
			body = `{"data":[{"id":"grok-cli-only"}]}`
		case "Bearer api":
			body = `{"data":[{"id":"grok-api-only"}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	defer func() { http.DefaultTransport = original }()
	s.registerModelRefreshCallback()
	defer registry.SetModelRefreshCallback(nil)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	defer func() { cancel(); <-stopped }()
	var removed atomic.Bool
	started := make(chan string, 16)
	go func() {
		defer close(stopped)
		registry.RunForkModels(ctx, "", func() []registry.CodexCatalogAccount { started <- "codex"; return nil }, func(provider string) []registry.CatalogAccount {
			var accounts []registry.CatalogAccount
			if !removed.Load() {
				accounts = s.forkCatalogAccounts(provider)
			}
			started <- provider
			return accounts
		})
	}()
	// each provider processes requests serially, so the next start fences publication
	await := func() {
		t.Helper()
		pending := map[string]bool{"codex": true, "claude": true, "xai": true}
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for len(pending) > 0 {
			select {
			case provider := <-started:
				delete(pending, provider)
			case <-timer.C:
				t.Fatalf("missing refresh for %v", pending)
			}
		}
	}
	await()
	for _, provider := range []string{"codex", "claude", "xai"} {
		refreshForkModelsForAuths([]watcher.AuthUpdate{{Action: watcher.AuthUpdateActionModify, Auth: &coreauth.Auth{Provider: provider}}})
		await()
	}
	check := func(id, model string, want bool) {
		t.Helper()
		if reg.ClientSupportsModel(id, model) != want {
			t.Errorf("%s support for %s, want %t", id, model, want)
		}
	}
	check("fork-max", "avencera/claude-new", true)
	check("fork-pro", "gmail/claude-new", true)
	check("fork-max", "avencera/claude-max-only", true)
	check("fork-pro", "gmail/claude-max-only", false)
	check("fork-pro", "claude-new", false)
	check("fork-cli", "grok-cli-only", true)
	check("fork-cli", "grok-api-only", false)
	check("fork-api", "grok-api-only", true)
	check("fork-api", "grok-cli-only", false)
	check("fork-cli", "grok-tts", true)
	check("fork-ck", "allowed", true)
	check("fork-ck", "blocked", false)
	check("fork-ck", "ignored", false)
	check("fork-xk", "grok-allowed", true)
	check("fork-xk", "grok-blocked", false)
	check("fork-xk", "ignored", false)
	removed.Store(true)
	refreshForkModelsForAuths([]watcher.AuthUpdate{{Action: watcher.AuthUpdateActionDelete}})
	await()
	registry.RequestForkModelRefresh()
	await()
	check("fork-max", "avencera/claude-new", false)
	check("fork-api", "grok-api-only", false)
}
