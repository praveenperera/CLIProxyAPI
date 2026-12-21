package cliproxy

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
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
		if len(accounts) != 6 {
			t.Fatalf("unexpected enabled accounts for %s: %d", provider, len(accounts))
		}
		for _, account := range accounts[2:] {
			if account.CatalogSession != nil {
				t.Fatalf("issued a fetch session to %s", account.Route.ID)
			}
		}
		if accounts[0].CatalogSession == nil || accounts[1].CatalogSession == nil || accounts[0].Token != "test" || accounts[0].ProxyURL != s.cfg.ProxyURL ||
			accounts[1].Token != "key" || accounts[1].ProxyURL != "direct" || accounts[1].Route.BaseURL != "https://custom.example/v1" ||
			accounts[0].ClientVersion == "" {
			t.Fatalf("wrong %s account selection, got %d accounts", provider, len(accounts))
		}
		if provider == "claude" && (accounts[0].Route.Mode != registry.ClaudeOAuth ||
			accounts[0].Route.BaseURL != "https://api.anthropic.com/v1" || accounts[1].Route.Mode != registry.ClaudeGateway) {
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
	t.Setenv("CODEX_HOME", t.TempDir())
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	s.cfg.ForceModelPrefix = true
	s.cfg.ClaudeKey = []config.ClaudeKey{{
		APIKey:         "key",
		Models:         []config.ClaudeModel{{Name: "claude-opus-9", Alias: "allowed"}, {Name: "two", Alias: "blocked"}},
		ExcludedModels: []string{"blocked"},
	}}
	s.cfg.XAIKey = []config.XAIKey{{
		APIKey:         "xkey",
		Models:         []config.XAIModel{{Name: "grok-one", Alias: "grok-allowed"}, {Name: "grok-two", Alias: "grok-blocked"}},
		ExcludedModels: []string{"grok-blocked"},
	}}
	s.coreManager.SetConfig(s.cfg)
	before := modelconfig.ResolveModelInfo("gpt-6.3-astra", "codex", nil)
	if before.Thinking == nil || before.ContextLength == 0 {
		t.Fatal("missing Codex baseline")
	}
	reg := GlobalModelRegistry()
	for _, a := range []*coreauth.Auth{
		{ID: "fork-codex", Provider: "codex", Attributes: map[string]string{"plan_type": "pro"}, Metadata: map[string]any{"access_token": "codex"}},
		{ID: "fork-official", Provider: "claude", Metadata: map[string]any{"access_token": "official"}},
		{ID: "fork-max", Provider: "claude", Prefix: "avencera", Attributes: map[string]string{"header:Anthropic-Beta": "context-1m-2025-08-07", "header:Accept-Encoding": "br", "header:Anthropic-Version": "wrong", "header:X-Extra": "kept"}, Metadata: map[string]any{"access_token": "max"}},
		{ID: "fork-pro", Provider: "claude", Prefix: "gmail", Metadata: map[string]any{"access_token": "pro"}},
		{ID: "fork-cli", Provider: "xai", Metadata: map[string]any{"access_token": "cli", "auth_kind": "oauth"}},
		{ID: "fork-api", Provider: "xai", Metadata: map[string]any{"access_token": "api", "auth_kind": "oauth", "using_api": true}},
		{ID: "fork-ck", Provider: "claude", Attributes: map[string]string{"api_key": "key", coreauth.AttributeSource: "config:claude[0]"}},
		{ID: "fork-xk", Provider: "xai", Attributes: map[string]string{"api_key": "xkey"}},
		{ID: "fork-oauth-gateway", Provider: "claude", Attributes: map[string]string{"base_url": "https://claude.example/prefix"}, Metadata: map[string]any{"auth_kind": "oauth", "access_token": "sk-ant-oat-gateway"}},
		{ID: "fork-delegated", Provider: "claude", Attributes: map[string]string{"base_url": "https://delegated.example"}, Metadata: map[string]any{"auth_kind": "oauth", "access_token": "delegated"}},
		{ID: "fork-oauth-default", Provider: "xai", Metadata: map[string]any{"auth_kind": "oauth", "access_token": "default", "base_url": "https://default.example/v1/"}},
		{ID: "fork-oauth-false", Provider: "xai", Attributes: map[string]string{"base_url": "https://false.example/v1"}, Metadata: map[string]any{"auth_kind": "oauth", "access_token": "false", "using_api": false}},
		{ID: "fork-gateway", Provider: "claude", Attributes: map[string]string{"base_url": "https://gateway.example", "header:X-Gateway": "claude", "header:Host": "wrong.example"}, Metadata: map[string]any{"auth_kind": "apikey", "access_token": "gateway"}},
		{ID: "fork-custom", Provider: "xai", Attributes: map[string]string{"base_url": "https://custom.example/v1", "header:X-Gateway": "xai"}, Metadata: map[string]any{"auth_kind": "apikey", "access_token": "custom"}},
	} {
		a.Status = coreauth.StatusActive
		if _, err := s.coreManager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	}
	original := http.DefaultTransport
	var oauthCalls atomic.Int32
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"data":[{"id":"ignored"}]}`
		switch r.Header.Get("Authorization") {
		case "Bearer codex":
			body = `{"models":[{"slug":"fork-next","display_name":"Next","description":"New model","visibility":"list","priority":1,"context_window":300000,"max_context_window":300000,"base_instructions":"instructions","supported_reasoning_levels":[{"effort":"high"}],"default_reasoning_level":"high","input_modalities":["text"]}]}`
		case "Bearer max", "Bearer pro", "Bearer official", "Bearer sk-ant-oat-gateway", "Bearer delegated":
			t.Error("OAuth bypassed the Claude transport")
		case "Bearer gateway":
			if r.URL.Host != "gateway.example" || r.Host != "gateway.example" || r.Header.Get("Host") != "" || r.Header.Get("X-Gateway") != "claude" || r.Header.Get("X-Api-Key") != "" {
				t.Error("wrong Claude gateway headers")
			}
			body = `{"data":[{"id":"gpt-6.3-astra"},{"id":"claude-gateway"},{"id":"claude-opus-9"},{"id":"claude-disabled","capabilities":{"thinking":{"supported":false}}}]}`
		case "Bearer default", "Bearer false":
			name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if r.Method != "GET" || r.URL.String() != "https://"+name+".example/v1/models" || !strings.HasPrefix(r.UserAgent(), "xai-grok-workspace/") {
				t.Error("wrong custom xAI OAuth request")
			}
			for _, header := range []string{"X-XAI-Token-Auth", "X-Grok-Client-Version", "X-Grok-Client-Identifier", "X-Authenticateresponse"} {
				if r.Header.Get(header) != "" {
					t.Error("unexpected CLI identity on custom xAI route")
				}
			}
			body = `{"data":[{"id":"grok-private-` + name + `"}]}`
		case "Bearer custom":
			if r.URL.Host != "custom.example" || r.Header.Get("X-Gateway") != "xai" {
				t.Error("wrong xAI gateway headers")
			}
			body = `{"data":[{"id":"grok-custom"}]}`
		case "Bearer cli":
			body = `{"data":[{"id":"grok-cli-only"},{"id":"grok-shared","supports_reasoning_effort":true,"reasoning_efforts":[{"value":"none"},{"value":"high"}]}]}`
		case "Bearer api":
			body = `{"data":[{"id":"grok-api-only"},{"id":"grok-shared"},{"id":"grok-disabled","supports_reasoning_effort":false}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	defer func() { http.DefaultTransport = original }()
	s.registerModelRefreshCallback()
	defer registry.SetModelRefreshCallback(nil)
	oauth := forkTransport(func(r *http.Request) (*http.Response, error) {
		oauthCalls.Add(1)
		body := `{"data":[{"id":"claude-new"}]}`
		switch r.Header.Get("Authorization") {
		case "Bearer sk-ant-oat-gateway":
			if r.Method != "GET" || r.URL.String() != "https://claude.example/prefix/v1/models?limit=100" ||
				r.Header.Get("X-Api-Key") != "" || r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || r.Header.Get("Anthropic-Version") != "2023-06-01" {
				t.Error("wrong custom Claude OAuth request")
			}
			body = `{"data":[{"id":"claude-private"},{"id":"foreign-model"}]}`
		case "Bearer delegated":
			if r.URL.Host != "delegated.example" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Anthropic-Beta") != "" {
				t.Error("wrong delegated Claude bearer request")
			}
			body = `{"data":[{"id":"claude-delegated"}]}`
		case "Bearer official":
			body = `{"data":[{"id":"claude-opus-9","capabilities":{"thinking":{"supported":true,"types":{"adaptive":{"supported":true}}},"effort":{"supported":true,"high":{"supported":true}}}}]}`
		case "Bearer max":
			if r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Accept-Encoding") != "" || r.Header.Get("X-Extra") != "kept" {
				t.Error("account headers changed Claude protocol or transport negotiation")
			}
			body = `{"data":[{"id":"claude-new"},{"id":"claude-max-only"},{"id":"claude-opus-5"}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), "cliproxy.roundtripper", oauth))
	stopped := make(chan struct{})
	defer func() { cancel(); <-stopped }()
	var removed atomic.Bool
	started := make(chan string, 16)
	go func() {
		defer close(stopped)
		registry.RunForkModels(ctx, "", func() registry.CodexCatalogSources {
			sources := s.forkCodexAccounts()
			started <- "codex"
			return sources
		}, func(provider string) []registry.CatalogAccount {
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
	check("fork-codex", "fork-next", true)
	checkForkRequestCapabilities(t, s)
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
	check("fork-oauth-gateway", "claude-private", true)
	check("fork-oauth-gateway", "foreign-model", false)
	check("fork-delegated", "claude-delegated", true)
	check("fork-delegated", "claude-private", false)
	check("fork-oauth-default", "grok-private-default", true)
	check("fork-oauth-false", "grok-private-false", true)
	check("fork-oauth-false", "grok-private-default", false)
	check("fork-gateway", "claude-gateway", true)
	check("fork-gateway", "gpt-6.3-astra", false)
	check("fork-custom", "grok-custom", true)
	check("fork-cli", "grok-custom", false)
	check("fork-max", "avencera/claude-gateway", false)
	if oauthCalls.Load() == 0 {
		t.Fatal("no requests on injected Claude transport")
	}
	if !reflect.DeepEqual(before, modelconfig.ResolveModelInfo("gpt-6.3-astra", "codex", nil)) {
		t.Fatal("gateway changed Codex metadata")
	}
	for provider, private := range map[string][]string{
		"claude": {"claude-gateway", "gpt-6.3-astra", "claude-private", "claude-delegated", "foreign-model"},
		"xai":    {"grok-custom", "grok-private-default", "grok-private-false"},
	} {
		if slices.ContainsFunc(registry.GetStaticModelDefinitionsByChannel(provider), func(m *registry.ModelInfo) bool { return slices.Contains(private, m.ID) }) {
			t.Fatalf("private gateway model reached the %s catalog", provider)
		}
	}
	check("fork-pro", "gmail/claude-opus-5", false)
	for _, state := range []string{"error", "unavailable", "expired", "disabled"} {
		for _, id := range []string{"fork-max", "fork-cli", "fork-codex"} {
			updated, ok, err := s.coreManager.Modify(t.Context(), id, 0, func(a *coreauth.Auth) error {
				a.Status = coreauth.StatusActive
				a.Unavailable = state == "unavailable"
				a.Disabled = state == "disabled"
				if state == "error" {
					a.Status = coreauth.StatusError
				}
				if state == "expired" {
					a.Metadata["expired"] = "2000-01-01T00:00:00Z"
				}
				return nil
			})
			if err != nil || !ok {
				t.Fatalf("updating %s: %v", id, err)
			}
			s.registerModelsForAuth(ctx, updated)
		}
		// wait for a full refresh after both account changes
		for range 2 {
			registry.RequestForkModelRefresh()
			await()
		}
		if found := slices.ContainsFunc(registry.GetCodexProModels(), func(m *registry.ModelInfo) bool { return m.ID == "fork-next" }); found != (state != "disabled") {
			t.Fatalf("%s: wrong Codex catalog", state)
		}
		if sources := s.forkCodexAccounts(); len(sources.Ready) != 0 || (sources.Paused == 1) != (state != "disabled") {
			t.Fatalf("%s: wrong Codex fetch eligibility", state)
		}
		check("fork-max", "avencera/claude-max-only", state != "disabled")
		check("fork-cli", "grok-cli-only", state != "disabled")
		check("fork-pro", "gmail/claude-opus-5", false)
		for id, model := range map[string]string{"fork-max": "claude-max-only", "fork-cli": "grok-cli-only"} {
			a, _ := s.coreManager.GetByID(id)
			list := forkCatalogRoute(a).Models()
			if slices.ContainsFunc(list, func(m *registry.ModelInfo) bool { return m.ID == model }) != (state != "disabled") {
				t.Fatalf("%s: wrong %s catalog", state, id)
			}
			if id == "fork-cli" && state != "disabled" && slices.ContainsFunc(list, func(m *registry.ModelInfo) bool { return m.ID == "grok-4.3" }) {
				t.Fatal("paused CLI account inherited API models")
			}
		}
	}
	removed.Store(true)
	refreshForkModelsForAuths([]watcher.AuthUpdate{{Action: watcher.AuthUpdateActionDelete}})
	await()
	registry.RequestForkModelRefresh()
	await()
	check("fork-max", "avencera/claude-new", false)
	check("fork-api", "grok-api-only", false)
}

func TestForkClaudeCredentialModes(t *testing.T) {
	s := &Service{coreManager: coreauth.NewManager(nil, nil, nil)}
	for _, a := range []*coreauth.Auth{
		{ID: "file", Metadata: map[string]any{"auth_kind": "apikey", "access_token": "file-key"}},
		{ID: "oauth-key", Attributes: map[string]string{"api_key": "sk-ant-oat-sample", "base_url": "https://API.ANTHROPIC.COM:443"}},
		{ID: "proxy", Attributes: map[string]string{"api_key": "key", "base_url": "https://api.anthropic.com:9443"}},
		{ID: "quota", Metadata: map[string]any{"access_token": "unavailable"}, Quota: coreauth.QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)}},
	} {
		a.Provider = "claude"
		if _, err := s.coreManager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	accounts := s.forkCatalogAccounts("claude")
	if len(accounts) != 4 {
		t.Fatalf("got %d accounts", len(accounts))
	}
	if a := accounts[0]; a.Route.Mode != registry.ClaudeKey || a.CatalogSession == nil || a.Token != "file-key" || a.UsesClaudeOAuth() {
		t.Fatal("misclassified file-backed Claude key")
	}
	if a := accounts[1]; a.Route.BaseURL != "https://api.anthropic.com/v1" || a.CatalogSession == nil || !a.UsesClaudeOAuth() || a.Transport == nil {
		t.Fatal("missing OAuth token transport")
	}
	if a := accounts[2]; a.Route.Mode != registry.ClaudeGateway {
		t.Fatal("custom port is not an Anthropic origin")
	}
	if accounts[3].CatalogSession != nil {
		t.Fatal("quota-blocked account can still fetch")
	}
}
