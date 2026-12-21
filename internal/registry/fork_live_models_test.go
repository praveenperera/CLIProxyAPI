package registry

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
)

func forkResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func forkAccount(mode CatalogMode, id, base string) CatalogAccount {
	a := CatalogAccount{Route: CatalogRoute{ID: id, Mode: mode, BaseURL: base}, CatalogSession: &CatalogSession{Token: "sample", ClientVersion: "1.2.3"}}
	if mode == ClaudeOAuth {
		a.Transport = func(context.Context) http.RoundTripper { return http.DefaultTransport }
	}
	return a
}

const forkClaudeBase = "https://api.anthropic.com/v1"
const forkCLIBase = "https://cli-chat-proxy.grok.com/v1"
const forkAPIBase = "https://api.x.ai/v1"

func TestForkClaudePaginationAndCapabilities(t *testing.T) {
	isolateForkModels(t)
	const model = `{"id":"claude-opus-5-6","display_name":"Claude Opus 5.6","created_at":"2026-12-21T00:00:00Z",
 "max_input_tokens":1000000,"max_tokens":128000,"capabilities":{
 "thinking":{"supported":true,"types":{"adaptive":{"supported":true},"disabled":{"supported":false},"between_tools":{"supported":false}}},
 "effort":{"supported":true,"xhigh":{"supported":true},"high":{"supported":true},"max":{"supported":true},"low":{"supported":true},"medium":{"supported":true}},
 "image_input":{"supported":true},"server_tools":{"supported":true,"web_search":{"supported":true}}}}`
	calls := 0
	http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "GET" || req.URL.Host != "api.anthropic.com" || req.URL.Path != "/v1/models" ||
			req.URL.Query().Get("limit") != "100" || req.Header.Get("X-Api-Key") != "" ||
			req.Header.Get("Authorization") != "Bearer sample" || req.Header.Get("Anthropic-Version") != "2023-06-01" ||
			req.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || req.UserAgent() != "claude-cli/1.2.3 (external, cli)" {
			t.Fatal("wrong Claude request")
		}
		switch req.URL.Query().Get("after_id") {
		case "":
			return forkResponse(`{"data":[null,{},{"id":42},{"id":"bad","max_tokens":-1},` + model + `],"has_more":true,"last_id":"opaque+id&"}`), nil
		case "opaque+id&":
			return forkResponse(`{"data":[` + strings.ReplaceAll(model, "opus", "sonnet") + `,
  {"id":"partial","created_at":"unknown"},
  {"id":"between","capabilities":{"thinking":{"supported":true,"types":{"between_tools":{"supported":true}}},
   "effort":{"supported":true,"high":{"supported":true},"max":{"supported":false}}}},
  {"id":"both","capabilities":{"thinking":{"supported":true,"types":{"between_tools":{"supported":true},"disabled":{"supported":true}}}}}],"has_more":false}`), nil
		default:
			t.Fatal("wrong Claude cursor")
			return nil, nil
		}
	})
	models, err := fetchForkClaudeModels(t.Context(), forkAccount(ClaudeOAuth, "max", forkClaudeBase))
	if err != nil || calls != 2 || len(models) != 5 {
		t.Fatalf("calls=%d models=%d err=%v", calls, len(models), err)
	}
	for i, id := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		m := models[i]
		if m.ID != id || m.Object != "model" || m.OwnedBy != "anthropic" || m.Type != "claude" ||
			m.Created != time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).Unix() || m.ContextLength != 1000000 ||
			m.MaxCompletionTokens != 128000 || !slices.Equal(m.SupportedInputModalities, []string{"text", "image"}) ||
			!slices.Equal(m.SupportedOutputModalities, []string{"text"}) || m.NativeCapabilities == nil ||
			m.NativeCapabilities.WebSearch == nil || !*m.NativeCapabilities.WebSearch {
			t.Fatalf("wrong model %+v", m)
		}
		if th := m.Thinking; th == nil || !th.DynamicAllowed || th.ZeroAllowed || th.BetweenToolsAllowed || th.DisableType != "" ||
			!slices.Equal(th.Levels, []string{"low", "medium", "high", "xhigh", "max"}) {
			t.Fatalf("unexpected %s thinking %+v", id, th)
		}
	}
	if m := models[2]; m.ID != "partial" || m.Created != 0 || m.DisplayName != "partial" || m.Thinking != nil ||
		!slices.Equal(m.SupportedInputModalities, []string{"text"}) {
		t.Fatalf("partial %+v", m)
	}
	if th := models[3].Thinking; th == nil || !th.ZeroAllowed || !th.BetweenToolsAllowed || th.DisableType != "between_tools" ||
		len(th.Levels) != 0 {
		t.Fatalf("between %+v", th)
	}
	if th := models[4].Thinking; th == nil || !th.ZeroAllowed || !th.BetweenToolsAllowed || th.DisableType != "" {
		t.Fatalf("both %+v", th)
	}
}

func TestForkCatalogCredentialsAndRedirects(t *testing.T) {
	isolateForkModels(t)
	calls := 0
	http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host != "custom.example" || req.URL.Path != "/custom/v1/models" || req.Header.Get("Authorization") != "Bearer sample" ||
			req.Header.Get("X-Api-Key") != "" || req.Header.Get("Anthropic-Beta") != "" || req.Header.Get("X-Gateway") != "route" {
			t.Fatal("wrong key or redirect followed")
		}
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://other.example/v1/models"}}, Body: http.NoBody}, nil
	})
	for _, account := range []CatalogAccount{
		forkAccount(ClaudeGateway, "insecure", "http://custom.example/v1"),
		forkAccount(ClaudeOAuth, "wrong", "https://api.anthropic.com.example/v1"),
		forkAccount(ClaudeOAuth, "wrong", forkCLIBase),
		forkAccount(XAIChatProxy, "wrong", forkAPIBase),
		forkAccount(XAIOAuth, "wrong", "https://api.x.ai@custom.example/v1"),
	} {
		if _, err := account.read(t.Context(), "/models", make(http.Header)); err == nil {
			t.Fatal("unexpected success")
		}
	}
	if calls != 0 {
		t.Fatalf("sent %d requests", calls)
	}
	account := forkAccount(ClaudeGateway, "key", "https://custom.example/custom/v1")
	account.Headers = http.Header{"X-Gateway": {"route"}}
	if _, err := fetchForkClaudeModels(t.Context(), account); err != forkCatalogStatus(302) || calls != 1 {
		t.Fatal("incorrect custom Claude redirect handling")
	}
	account.ProxyURL = "invalid://proxy"
	if _, err := fetchForkClaudeModels(t.Context(), account); err == nil || calls != 1 {
		t.Fatal("ignored account proxy")
	}
}

func TestForkClaudeRejectsIncompleteRefresh(t *testing.T) {
	isolateForkModels(t)
	for scenario, want := range map[string]int{"missing": 1, "repeat": 2, "limit": 20, "invalid": 1, "outage": 2} {
		calls := 0
		http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			cursor := fmt.Sprint(calls)
			switch scenario {
			case "missing":
				cursor = ""
			case "repeat":
				cursor = "unchanged"
			case "invalid":
				return forkResponse(`{"data":[null,{"id":false}]}`), nil
			case "outage":
				if calls > 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return forkResponse(fmt.Sprintf(`{"data":[{"id":"partial"}],"has_more":true,"last_id":%q}`, cursor)), nil
		})
		if models, err := fetchForkClaudeModels(t.Context(), forkAccount(ClaudeOAuth, "pro", forkClaudeBase)); err == nil ||
			len(models) > 0 || calls != want {
			t.Fatalf("%s: calls=%d err=%v", scenario, calls, err)
		}
	}
}

func TestForkXAIRoutes(t *testing.T) {
	isolateForkModels(t)
	cli := forkAccount(XAIChatProxy, "one", forkCLIBase)
	api := forkAccount(XAIOAuth, "two", forkAPIBase)
	key := forkAccount(XAIKey, "three", "https://custom.example/v1")
	http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.Header.Get("Authorization") != "Bearer sample" || req.UserAgent() != "xai-grok-workspace/1.2.3" {
			t.Fatal("incorrect xAI auth")
		}
		if req.URL.String() == forkCLIBase+"/models" {
			if req.Header.Get("X-XAI-Token-Auth") != "xai-grok-cli" || req.Header.Get("x-grok-client-version") != "1.2.3" ||
				req.Header.Get("x-grok-client-identifier") != "grok-shell" ||
				req.Header.Get("x-authenticateresponse") != "authenticate-response" {
				t.Fatal("missing CLI identity")
			}
			return forkResponse(`{"object":"list","data":[{},{"id":"grok-next","model":"other","name":"Grok Next","context_window":256000,
 "supports_backend_search":true,"supports_reasoning_effort":true,
 "reasoning_efforts":[{"id":"xhigh"},{"value":"medium"},{"id":"low"}]},{"id":"grok-4.7-build-fast"}]}`), nil
		}
		for _, h := range []string{"X-XAI-Token-Auth", "x-grok-client-version", "x-grok-client-identifier", "x-authenticateresponse"} {
			if req.Header.Get(h) != "" {
				t.Fatal("leaked CLI identity")
			}
		}
		switch req.URL.String() {
		case forkAPIBase + "/models":
			return forkResponse(`{"data":[{"id":"grok-api","created":123,"context_length":900000,"aliases":["other"]}]}`), nil
		case forkAPIBase + "/language-models":
			return forkResponse(`{"models":[{"id":"grok-api","input_modalities":["text","image"],"output_modalities":["text"]},{"id":"other"}]}`), nil
		case key.Route.BaseURL + "/models":
			return forkResponse(`{"data":[{"id":"grok-key"}]}`), nil
		default:
			t.Fatal("unexpected xAI URL")
			return nil, nil
		}
	})
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{cli, api, key})
	cliModels, apiModels, keyModels := cli.Route.Models(), api.Route.Models(), key.Route.Models()
	m := findStaticModel(cliModels, "grok-next")
	if m == nil || m.Name != "grok-next" || m.Type != "xai" || m.OwnedBy != "xai" || m.DisplayName != "Grok Next" ||
		m.ContextLength != 256000 || m.NativeCapabilities == nil || m.NativeCapabilities.WebSearch == nil ||
		!*m.NativeCapabilities.WebSearch || m.Thinking == nil ||
		!slices.Equal(m.Thinking.Levels, []string{"low", "medium", "xhigh"}) {
		t.Fatalf("CLI metadata %+v", m)
	}
	if m := findStaticModel(apiModels, "grok-api"); m == nil || m.Created != 123 || m.ContextLength != 900000 ||
		!slices.Equal(m.SupportedInputModalities, []string{"text", "image"}) || m.Thinking != nil {
		t.Fatalf("API metadata %+v", m)
	}
	if m := findStaticModel(keyModels, "grok-key"); m == nil || m.DisplayName != m.ID || !slices.Equal(m.SupportedOutputModalities, []string{"text"}) {
		t.Fatalf("API key metadata %+v", m)
	}
	for _, models := range [][]*ModelInfo{cliModels, apiModels, keyModels} {
		for _, id := range []string{"grok-tts", "grok-imagine-image", "grok-imagine-video"} {
			if findStaticModel(models, id) == nil {
				t.Fatalf("missing %s", id)
			}
		}
		if findStaticModel(models, "other") != nil {
			t.Fatal("invented alias")
		}
	}
	if findStaticModel(cliModels, "grok-api") != nil || findStaticModel(apiModels, "grok-next") != nil ||
		findStaticModel(keyModels, "grok-api") != nil || findStaticModel(apiModels, "grok-4.7-build-fast") != nil {
		t.Fatal("mixed xAI routes")
	}
}

func TestForkCatalogPrecedenceAndIsolation(t *testing.T) {
	isolateForkModels(t)
	claude := forkAccount(ClaudeOAuth, "max", forkClaudeBase)
	pro := forkAccount(ClaudeOAuth, "pro", forkClaudeBase)
	pro.Token = "second"
	xai := forkAccount(XAIChatProxy, "cli", forkCLIBase)
	codex := []CodexCatalogAccount{{AccessToken: "sample"}}
	outage := ""
	second := false
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == outage {
			return nil, context.DeadlineExceeded
		}
		switch r.URL.Host {
		case "chatgpt.com":
			return forkResponse(`{"models":[` + forkNativeModel + `]}`), nil
		case "api.anthropic.com":
			if r.Header.Get("Authorization") == "Bearer second" && !second {
				return forkResponse(`{"data":[{"id":"known"}]}`), nil
			}
			return forkResponse(`{"data":[{"id":"known"},{"id":"new","display_name":"Live"}]}`), nil
		case "cli-chat-proxy.grok.com":
			return forkResponse(`{"data":[{"id":"known"},{"id":"new","name":"Live"}]}`), nil
		default:
			t.Fatal("unexpected host")
			return nil, nil
		}
	})
	var changed []string
	SetModelRefreshCallback(func(names []string) { changed = append(changed, names...) })
	base := []byte(`{"claude":[{"id":"known","display_name":"Base"}],"xai":[{"id":"known","display_name":"Base"}],"codex-pro":[{"id":"test-next","display_name":"Base"}]}`)
	publish := func() {
		t.Helper()
		if _, err := publishCatalogBytes(base); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	refresh := func() {
		refreshForkProvider(t.Context(), "claude", []CatalogAccount{claude, pro})
		refreshForkProvider(t.Context(), "xai", []CatalogAccount{xai})
		refreshForkCodex(t.Context(), CodexCatalogSources{Ready: codex})
	}
	check := func(known, newName, codexName string) {
		t.Helper()
		for _, models := range [][]*ModelInfo{GetClaudeModels(), GetXAIModels(), claude.Route.Models(), xai.Route.Models()} {
			for id, name := range map[string]string{"known": known, "new": newName} {
				if m := findStaticModel(models, id); m == nil || m.DisplayName != name {
					t.Fatalf("want %s %s, got %+v", id, name, m)
				}
			}
		}
		if m := findStaticModel(GetCodexProModels(), "test-next"); m == nil || m.DisplayName != codexName {
			t.Fatalf("wrong Codex base %+v", m)
		}
		if m := findStaticModel(GetCodexTeamModels(), "test-next"); m == nil || m.DisplayName != "Next" {
			t.Fatalf("wrong Codex live %+v", m)
		}
	}
	refresh()
	check("Base", "Live", "Base")
	if findStaticModel(pro.Route.Models(), "new") != nil {
		t.Fatal("Max model on Pro")
	}
	if _, err := publishCatalogBytes([]byte(`{"claude":[{"id":"new","display_name":"Upstream"},{"id":"legacy"}]}`)); err != nil {
		t.Fatal(err)
	}
	if findStaticModel(pro.Route.Models(), "new") != nil || findStaticModel(pro.Route.Models(), "legacy") == nil {
		t.Fatal("base update changed account access")
	}
	publish()
	for _, provider := range []string{"claude", "xai", "codex"} {
		if !slices.Contains(changed, provider) {
			t.Fatalf("missing notification %s", provider)
		}
	}
	changed = nil
	second = true
	refresh()
	if findStaticModel(pro.Route.Models(), "new") == nil || !slices.Equal(changed, []string{"claude"}) {
		t.Fatalf("account-only change lost %v", changed)
	}
	publish()
	check("Base", "Live", "Base")
	dir := forkDirectory{path: t.TempDir()}
	path := filepath.Join(dir.path, "override.json")
	if err := os.WriteFile(path, []byte(`{"claude":[{"id":"known","display_name":"Local"},{"id":"new","display_name":"Local"}],
 "grok":[{"id":"grok-tts","display_name":"Local"},{"id":"known","display_name":"Local"},{"id":"new","display_name":"Local"}],
 "codex-pro":[{"id":"test-next","display_name":"Local"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	refresh()
	publish()
	check("Local", "Local", "Local")
	for _, list := range [][]*ModelInfo{GetXAIModels(), xai.Route.Models(), GetStaticModelDefinitionsByChannel("grok")} {
		if m := findStaticModel(list, "grok-tts"); m == nil || m.DisplayName != "Local" {
			t.Fatal("built-in replaced local override")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	check("Base", "Live", "Base")
	if m := findStaticModel(GetXAIModels(), "grok-tts"); m == nil || m.DisplayName == "Local" {
		t.Fatal("built-in did not return")
	}
	for _, outage = range []string{"api.anthropic.com", "cli-chat-proxy.grok.com", "chatgpt.com"} {
		refresh()
		check("Base", "Live", "Base")
	}
	refreshForkProvider(t.Context(), "claude", nil)
	if findStaticModel(GetClaudeModels(), "new") != nil || findStaticModel(GetClaudeModels(), "known") == nil ||
		findStaticModel(GetXAIModels(), "new") == nil || findStaticModel(GetCodexTeamModels(), "test-next") == nil {
		t.Fatal("incorrect Claude removal")
	}
	refreshForkProvider(t.Context(), "xai", nil)
	if findStaticModel(GetXAIModels(), "new") != nil || findStaticModel(GetXAIModels(), "known") == nil ||
		findStaticModel(GetCodexTeamModels(), "test-next") == nil {
		t.Fatal("incorrect xAI removal")
	}
	outage = ""
	refresh()
	check("Base", "Live", "Base")
}

func TestForkRefreshLifecycle(t *testing.T) {
	isolateForkModels(t)
	dir := t.TempDir()
	t.Setenv("CLIPROXY_EXTRA_MODELS_DIR", dir)
	original := forkRefresh
	defer func() { forkRefresh = original }()
	for _, local := range []bool{false, true} {
		SetLocalModelCatalogs(local)
		defer SetLocalModelCatalogs(false)
		synctest.Test(t, func(t *testing.T) {
			forkRefresh = make(chan struct{}, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var codex, claude, xai atomic.Int32
			release := make(chan struct{})
			go RunForkModels(ctx, "", func() CodexCatalogSources { codex.Add(1); return CodexCatalogSources{} }, func(provider string) []CatalogAccount {
				if provider == "claude" {
					claude.Add(1)
					select {
					case <-release:
					case <-ctx.Done():
					}
				} else {
					xai.Add(1)
				}
				return nil
			})
			synctest.Wait()
			check := func(c, a, x int32) {
				t.Helper()
				if local {
					c, a, x = 0, 0, 0
				}
				if codex.Load() != c || claude.Load() != a || xai.Load() != x {
					t.Fatalf("local=%v calls=%d,%d,%d want %d,%d,%d", local, codex.Load(), claude.Load(), xai.Load(), c, a, x)
				}
			}
			check(1, 1, 1)
			path := filepath.Join(dir, "local.json")
			if err := os.WriteFile(path, []byte(`{"claude":[{"id":"local-only"}]}`), 0600); err != nil {
				t.Fatal(err)
			}
			<-time.After(3 * time.Second)
			synctest.Wait()
			if findStaticModel(GetClaudeModels(), "local-only") == nil {
				t.Fatal("local reload missed")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			RequestForkModelRefresh()
			synctest.Wait()
			check(2, 1, 2)
			if findStaticModel(GetClaudeModels(), "local-only") != nil {
				t.Fatal("management refresh missed file removal")
			}
			close(release)
			synctest.Wait()
			check(2, 2, 2)
			<-time.After(10 * time.Minute)
			synctest.Wait()
			check(3, 3, 3)
		})
	}
}

func TestForkRouteChangeDoesNotInheritStaleAccess(t *testing.T) {
	isolateForkModels(t)
	cli := forkAccount(XAIChatProxy, "same", forkCLIBase)
	api := forkAccount(XAIOAuth, "same", forkAPIBase)
	available := false
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case forkCLIBase + "/models":
			return forkResponse(`{"data":[{"id":"grok-new-cli"}]}`), nil
		case forkAPIBase + "/models":
			if available {
				return forkResponse(`{"data":[{"id":"grok-new-api","context_length":12000}]}`), nil
			}
		case forkAPIBase + "/language-models":
			return nil, context.DeadlineExceeded
		default:
			t.Fatal("unexpected xAI endpoint")
		}
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
	})
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{cli})
	if findStaticModel(cli.Route.Models(), "grok-new-cli") == nil {
		t.Fatal("missing CLI model")
	}
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{api})
	if findStaticModel(GetXAIModels(), "grok-new-cli") != nil || findStaticModel(api.Route.Models(), "grok-new-cli") != nil {
		t.Fatal("API route inherited CLI access")
	}
	available = true
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{api})
	available = false
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{api})
	if m := findStaticModel(api.Route.Models(), "grok-new-api"); m == nil || m.ContextLength != 12000 || !slices.Equal(m.SupportedInputModalities, []string{"text"}) {
		t.Fatal("lost API catalog after optional metadata timeout or subsequent denial")
	}
}

func TestForkClaudeOAuthTransportAndCredentials(t *testing.T) {
	isolateForkModels(t)
	calls := 0
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("X-Api-Key") != "sample" || r.Header.Get("Authorization") != "" || r.Header.Get("Anthropic-Beta") != "" {
			t.Fatal("unexpected credentials on standard transport")
		}
		return forkResponse(`{"data":[{"id":"claude-a"}]}`), nil
	})
	key := forkAccount(ClaudeKey, "key", forkClaudeBase)
	if models, err := fetchForkClaudeModels(t.Context(), key); err != nil || len(models) != 1 || models[0].ID != "claude-a" {
		t.Fatal("official key discovery failed")
	}
	for _, mode := range []CatalogMode{ClaudeOAuth, ClaudeKey} {
		a := forkAccount(mode, "oauth", forkClaudeBase)
		if mode == ClaudeKey {
			a.Token = "sk-ant-oat-example"
		}
		injected := 0
		a.Transport = func(ctx context.Context) http.RoundTripper {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("missing catalog deadline")
			}
			return forkTransport(func(r *http.Request) (*http.Response, error) {
				injected++
				if r.URL.Host != "api.anthropic.com" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "Bearer "+a.Token ||
					r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
					t.Fatal("wrong OAuth request")
				}
				return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://other.example/v1/models"}}, Body: http.NoBody}, nil
			})
		}
		if _, err := fetchForkClaudeModels(t.Context(), a); err != forkCatalogStatus(307) || injected != 1 || calls != 1 {
			t.Fatalf("transport or redirect failure: %v", err)
		}
	}
}

func TestForkClaudeBudgetAndAdaptiveThinking(t *testing.T) {
	for _, tc := range []struct {
		types    string
		min, max int
		levels   []string
	}{
		{`"enabled":{"supported":true}`, 1024, 128000, nil},
		{`"enabled":{"supported":false},"adaptive":{"supported":false}`, 0, 0, nil},
		{`"enabled":{"supported":true},"adaptive":{"supported":true}`, 1024, 128000, []string{"high"}},
		{`"adaptive":{"supported":true}`, 0, 0, []string{"high"}},
	} {
		m := parseForkClaudeModel([]byte(`{"id":"claude-test","capabilities":{
  "thinking":{"supported":true,"types":{` + tc.types + `}},
  "effort":{"supported":true,"high":{"supported":true}}}}`))
		if m == nil || m.Thinking == nil || m.Thinking.Min != tc.min || m.Thinking.Max != tc.max ||
			!slices.Equal(m.Thinking.Levels, tc.levels) {
			t.Fatalf("wrong thinking support for %s", tc.types)
		}
	}
	budget := parseForkClaudeModel([]byte(`{"id":"claude-budget","capabilities":{"thinking":{"supported":true,"types":{"enabled":{"supported":true}}}}}`))
	if budget == nil || budget.Thinking == nil || budget.Thinking.Min != 1024 || budget.Thinking.Max != 128000 || len(budget.Thinking.Levels) != 0 {
		t.Fatal("missing budget-only range")
	}
}

func TestForkAccountAccessAcrossPauseAndRemoval(t *testing.T) {
	isolateForkModels(t)
	if _, err := publishCatalogBytes([]byte(`{"claude":[{"id":"claude-max"},{"id":"legacy"}],"xai":[{"id":"grok-api"}]}`)); err != nil {
		t.Fatal(err)
	}
	max := forkAccount(ClaudeOAuth, "max", forkClaudeBase)
	pro := forkAccount(ClaudeOAuth, "pro", forkClaudeBase)
	pro.Token = "pro"
	cli := forkAccount(XAIChatProxy, "cli", forkCLIBase)
	calls := 0
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host == "cli-chat-proxy.grok.com" {
			return forkResponse(`{"data":[{"id":"grok-cli"}]}`), nil
		}
		if r.Header.Get("Authorization") == "Bearer pro" {
			return forkResponse(`{"data":[{"id":"claude-pro"}]}`), nil
		}
		return forkResponse(`{"data":[{"id":"claude-max"},{"id":"claude-new"}]}`), nil
	})
	refreshForkProvider(t.Context(), "claude", []CatalogAccount{max, pro})
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{cli})
	max.CatalogSession, cli.CatalogSession = nil, nil
	refreshForkProvider(t.Context(), "claude", []CatalogAccount{max, pro})
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{cli})
	if calls != 4 || findStaticModel(max.Route.Models(), "claude-new") == nil || findStaticModel(pro.Route.Models(), "claude-max") != nil ||
		findStaticModel(cli.Route.Models(), "grok-cli") == nil || findStaticModel(cli.Route.Models(), "grok-api") != nil {
		t.Fatalf("paused accounts lost access boundaries or fetched, calls=%d", calls)
	}
	refreshForkProvider(t.Context(), "claude", []CatalogAccount{pro})
	if findStaticModel(GetClaudeModels(), "claude-new") != nil || findStaticModel(pro.Route.Models(), "claude-max") != nil ||
		findStaticModel(pro.Route.Models(), "legacy") == nil {
		t.Fatal("removing Max expanded Pro or removed legacy IDs")
	}
}

func TestForkLocalOverrideChangesAccessOnly(t *testing.T) {
	isolateForkModels(t)
	if _, err := publishCatalogBytes([]byte(`{"claude":[{"id":"claude-common"},{"id":"claude-max"}],"xai":[{"id":"grok-cli"},{"id":"grok-next"}]}`)); err != nil {
		t.Fatal(err)
	}
	max := forkAccount(ClaudeOAuth, "max", forkClaudeBase)
	pro := forkAccount(ClaudeOAuth, "pro", forkClaudeBase)
	pro.Token = "pro"
	cli := forkAccount(XAIChatProxy, "cli", forkCLIBase)
	http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "cli-chat-proxy.grok.com" {
			return forkResponse(`{"data":[{"id":"grok-cli"}]}`), nil
		}
		if r.Header.Get("Authorization") == "Bearer pro" {
			return forkResponse(`{"data":[{"id":"claude-common"}]}`), nil
		}
		return forkResponse(`{"data":[{"id":"claude-max"}]}`), nil
	})
	refreshForkProvider(t.Context(), "claude", []CatalogAccount{max, pro})
	refreshForkProvider(t.Context(), "xai", []CatalogAccount{cli})
	dir := forkDirectory{path: t.TempDir()}
	file := filepath.Join(dir.path, "route.json")
	for _, tc := range []struct {
		section, provider, id string
		route                 CatalogRoute
	}{
		{"claude", "claude", "claude-max", pro.Route},
		{"grok", "xai", "grok-next", cli.Route},
	} {
		before := getModels()
		models := GetStaticModelDefinitionsByChannel(tc.provider)
		index := slices.IndexFunc(models, func(m *ModelInfo) bool { return m.ID == tc.id })
		if index < 0 || findStaticModel(tc.route.Models(), tc.id) != nil {
			t.Fatal("missing base model")
		}
		var changed []string
		SetModelRefreshCallback(func(names []string) { changed = append(changed, names...) })
		// include trailing built-ins so even the order of the combined catalog stays identical
		raw, err := json.Marshal(map[string][]*ModelInfo{tc.section: models[index:]})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		for _, add := range []bool{true, false} {
			if !add {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			changed = nil
			dir.reload(false)
			if !slices.Contains(changed, tc.provider) || len(detectChangedProviders(before, getModels())) != 0 {
				t.Fatalf("%s add=%v missing access-only notification: %v", tc.section, add, changed)
			}
			if (findStaticModel(tc.route.Models(), tc.id) != nil) != add {
				t.Fatal("wrong per-account override")
			}
			changed = nil
			dir.reload(true)
			if len(changed) > 0 {
				t.Fatalf("unchanged file notified %v", changed)
			}
		}
	}
}

func TestForkBaseChangesRefreshFallbackAccounts(t *testing.T) {
	for _, tc := range []struct {
		provider, base, model string
		mode                  CatalogMode
	}{
		{"claude", forkClaudeBase, "claude-fallback", ClaudeOAuth},
		{"xai", forkCLIBase, "grok-fallback", XAIChatProxy},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			isolateForkModels(t)
			if _, err := publishCatalogBytes([]byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			live := forkAccount(tc.mode, "fork-live", tc.base)
			fallback := forkAccount(tc.mode, "fork-fallback", tc.base)
			fallback.CatalogSession = nil
			http.DefaultTransport = forkTransport(func(r *http.Request) (*http.Response, error) {
				return forkResponse(`{"data":[{"id":"` + tc.model + `","capabilities":{"thinking":{"supported":false}},"supports_reasoning_effort":false}]}`), nil
			})
			refreshForkProvider(t.Context(), tc.provider, []CatalogAccount{live, fallback})
			before := getModels()
			model := findStaticModel(live.Route.Models(), tc.model)
			if model == nil {
				t.Fatal("missing live model")
			}
			withModel, err := json.Marshal(map[string][]*ModelInfo{tc.provider: {model}})
			if err != nil {
				t.Fatal(err)
			}
			reg := GetGlobalRegistry()
			for _, a := range []CatalogAccount{live, fallback} {
				t.Cleanup(func() { reg.UnregisterClient(a.Route.ID) })
			}
			var changed []string
			SetModelRefreshCallback(func(names []string) {
				changed = append(changed, names...)
				if slices.Contains(names, tc.provider) {
					for _, a := range []CatalogAccount{live, fallback} {
						reg.RegisterClient(a.Route.ID, tc.provider, a.Route.Models())
					}
				}
			})
			var data []byte
			updater := catalogUpdater{
				fetch:   func(context.Context, string) ([]byte, error) { return data, nil },
				publish: publishCatalogBytes,
			}
			check := func(want bool) {
				t.Helper()
				if !slices.Equal(changed, []string{tc.provider}) || len(detectChangedProviders(before, getModels())) != 0 {
					t.Fatalf("fallback=%v: wrong providers %v or combined catalog changed", want, changed)
				}
				if !reg.ClientSupportsModel(live.Route.ID, tc.model) || reg.ClientSupportsModel(fallback.Route.ID, tc.model) != want {
					t.Fatalf("fallback=%v: stale account registration", want)
				}
				changed = nil
			}
			changed = nil
			for _, add := range []bool{true, false} {
				data = []byte(`{}`)
				if add {
					data = withModel
				}
				updater.refresh(t.Context(), "fixture", 0)
				check(add)
				updater.refresh(t.Context(), "fixture", 0)
				if len(changed) != 0 {
					t.Fatalf("unchanged base triggered refresh %v", changed)
				}
			}
			forkModels.update(func() { *forkSections(&forkModels.base)[tc.provider] = []*ModelInfo{model} })
			check(true)
			forkModels.update(func() { *forkSections(&forkModels.base)[tc.provider] = nil })
			check(false)
		})
	}
}
