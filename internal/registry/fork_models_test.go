package registry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

const forkNativeModel = `{
	"slug":"test-next","display_name":"Next","description":"Native model",
	"visibility":"list","priority":1,"context_window":300000,"max_context_window":600000,
	"model_messages":{"instructions_template":"native instructions"},
	"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}],"default_reasoning_level":"high",
	"input_modalities":["text","image"],"supports_search_tool":true,"supports_reasoning_effort_updates":true,
	"use_responses_lite":true,"new_client_field":"preserved"
}`

type forkTransport func(*http.Request) (*http.Response, error)

func (transport forkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func isolateForkModels(t *testing.T) {
	t.Helper()
	t.Setenv("CODEX_HOME", t.TempDir())
	original := getModels()
	client := GetCodexClientModelsJSON()
	transport := http.DefaultTransport
	refreshCallbackMu.Lock()
	callback, pending := refreshCallback, pendingRefreshChanges
	refreshCallback, pendingRefreshChanges = nil, nil
	refreshCallbackMu.Unlock()
	t.Cleanup(func() {
		http.DefaultTransport = transport
		forkModels.mu.Lock()
		forkModels.live, forkModels.files = nil, nil
		forkModels.accounts = nil
		forkModels.claudeAdvertised = nil
		forkModels.base = *original
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
		forkModels.mu.Unlock()
		if _, err := loadCodexClientModelsFromBytes(client, "restore"); err != nil {
			t.Fatal(err)
		}
		refreshCallbackMu.Lock()
		refreshCallback, pendingRefreshChanges = callback, pending
		refreshCallbackMu.Unlock()
	})
}

func TestForkLiveModelsAcrossRefresh(t *testing.T) {
	isolateForkModels(t)
	if err := os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "version.json"), []byte(`{"latest_version":"0.200.3"}`), 0600); err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") == "Bearer unavailable" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		if req.Method != "GET" || req.URL.String() != "https://chatgpt.com/backend-api/codex/models?client_version=0.200.3" ||
			req.Header.Get("Authorization") != "Bearer sample" || req.Header.Get("ChatGPT-Account-Id") != "account" {
			t.Fatal("incorrect native catalog request")
		}
		body := `{"models":[{},` + forkNativeModel + `,` + forkNativeModel + `]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	var changed []string
	SetModelRefreshCallback(func(providers []string) { changed = providers })
	refreshForkCodex(t.Context(), CodexCatalogSources{Ready: []CodexCatalogAccount{{AccessToken: "unavailable"}, {AccessToken: "sample", AccountID: "account"}}})
	if !slices.Contains(changed, "codex") {
		t.Fatalf("no Codex registration update: %v", changed)
	}
	check := func() {
		t.Helper()
		for _, tier := range [][]*ModelInfo{GetCodexTeamModels(), GetCodexPlusModels(), GetCodexProModels()} {
			model := findStaticModel(tier, "test-next")
			if model == nil || model.ContextLength != 300000 || model.Thinking == nil || !slices.Equal(model.Thinking.Levels, []string{"low", "high"}) ||
				!slices.Equal(model.SupportedInputModalities, []string{"text", "image"}) || !model.SupportConfigurationUpdate {
				t.Fatalf("wrong live model: %+v", model)
			}
		}
		if findStaticModel(GetCodexFreeModels(), "test-next") != nil {
			t.Fatal("changed free tier")
		}
		entry := ojson.GetBytes(GetCodexClientModelsJSON(), `models.#(slug=="test-next")`)
		if entry.Get("base_instructions").String() != "native instructions" || entry.Get("minimal_client_version").String() != "0.200.3" ||
			entry.Get("new_client_field").String() != "preserved" || !CodexClientModelUsesResponsesLite("test-next") ||
			!slices.Equal(CodexClientModelThinkingLevels("test-next"), []string{"low", "high"}) {
			t.Fatalf("wrong native model: %s", entry.Raw)
		}
	}
	check()
	dir := forkDirectory{path: t.TempDir()}
	override := strings.Replace(forkNativeModel, `"Next"`, `"Override"`, 1)
	if err := os.WriteFile(filepath.Join(dir.path, "override.json"), []byte(override), 0600); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	if model := findStaticModel(GetCodexPlusModels(), "test-next"); model == nil || model.DisplayName != "Override" ||
		ojson.GetBytes(GetCodexClientModelsJSON(), `models.#(slug=="test-next").display_name`).String() != "Override" {
		t.Fatal("file did not override live model in both catalogs")
	}
	if err := os.Remove(filepath.Join(dir.path, "override.json")); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	check()
	if _, err := generalCatalogUpdater.publish(embeddedModelsJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := codexCatalogUpdater.publish(embeddedCodexClientModelsJSON); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := generalCatalogUpdater.publish([]byte(`{"codex-team":[{"id":"test-next","context_length":42}]}`)); err != nil {
		t.Fatal(err)
	}
	if models := getModels().CodexTeam; len(models) != 1 || models[0].ContextLength != 42 {
		t.Fatalf("upstream team definition lost or duplicated: %+v", models)
	}
	upstream := []byte(`{"models":[` + strings.Replace(forkNativeModel, `"display_name":"Next"`, `"display_name":"Upstream","base_instructions":"upstream","minimal_client_version":"1.0.0"`, 1) + `]}`)
	if _, err := codexCatalogUpdater.publish(upstream); err != nil || !bytes.Equal(GetCodexClientModelsJSON(), upstream) {
		t.Fatalf("upstream client definition lost or duplicated: %v", err)
	}
}

func TestForkLiveFailureKeepsLastCatalogUntilAccountRemoval(t *testing.T) {
	isolateForkModels(t)
	base := GetCodexClientModelsJSON()
	accounts := []CodexCatalogAccount{{AccessToken: "example"}}
	for _, failure := range []error{context.DeadlineExceeded, nil} {
		live, err := parseForkCodexModel([]byte(forkNativeModel), "0.177.1")
		if err != nil {
			t.Fatal(err)
		}
		forkModels.update(func() { forkModels.live = []forkCodexModel{live} })
		http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
			if failure != nil {
				return nil, failure
			}
			return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
		})
		refreshForkCodex(t.Context(), CodexCatalogSources{Ready: accounts})
		if !CodexClientModelUsesResponsesLite("test-next") || findStaticModel(GetCodexProModels(), "test-next") == nil {
			t.Fatal("transient failure evicted discovered models")
		}
	}
	refreshForkCodex(t.Context(), CodexCatalogSources{})
	if !bytes.Equal(GetCodexClientModelsJSON(), base) || findStaticModel(GetCodexProModels(), "test-next") != nil {
		t.Fatal("account removal did not restore base catalogs")
	}
}

func TestForkDropInReloadAndFallback(t *testing.T) {
	isolateForkModels(t)
	base := GetCodexClientModelsJSON()
	dir := forkDirectory{path: t.TempDir()}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir.path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("bad.json", `{"claude":[`)
	write("partial.json", `{"claude":[{"id":"invalid"}],"codex-team":[null]}`)
	write("native.json", forkNativeModel)
	write("static.json", `{"devin":[{"id":"test-devin"}],"grok":[{"id":"test-grok"}],"claude":[{"id":"test-claude"}],"codex-pro":[{"id":"test-pro"}]}`)
	dir.reload(false)
	if LookupDevinModel("test-devin") == nil || findStaticModel(GetXAIModels(), "test-grok") == nil || findStaticModel(GetClaudeModels(), "test-claude") == nil ||
		findStaticModel(GetClaudeModels(), "invalid") != nil || findStaticModel(GetCodexProModels(), "test-pro") == nil || findStaticModel(GetCodexPlusModels(), "test-pro") != nil {
		t.Fatal("incorrect static file or partial invalid file applied")
	}
	http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("ChatGPT-Account-Id") != "" {
			t.Fatal("sent unexpected account header")
		}
		return nil, errors.New("sample secret")
	})
	for _, accounts := range [][]CodexCatalogAccount{nil, {{AccessToken: "sample"}}} {
		refreshForkCodex(t.Context(), CodexCatalogSources{Ready: accounts})
		if !CodexClientModelUsesResponsesLite("test-next") || findStaticModel(GetCodexTeamModels(), "test-next") == nil || len(GetClaudeModels()) < 2 {
			t.Fatal("unavailable live catalog removed file or base models")
		}
	}
	write("native.json", strings.Replace(forkNativeModel, `"Next"`, `"Replacement"`, 1))
	write("static.json", `{"claude":[{"id":"replacement"}]}`)
	dir.reload(false)
	if _, err := generalCatalogUpdater.publish(embeddedModelsJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := codexCatalogUpdater.publish(embeddedCodexClientModelsJSON); err != nil {
		t.Fatal(err)
	}
	if findStaticModel(GetClaudeModels(), "replacement") == nil || findStaticModel(GetClaudeModels(), "test-claude") != nil ||
		ojson.GetBytes(GetCodexClientModelsJSON(), `models.#(slug=="test-next").display_name`).String() != "Replacement" {
		t.Fatal("file change lost on catalog refresh")
	}
	if err := os.RemoveAll(dir.path); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	if !bytes.Equal(GetCodexClientModelsJSON(), base) || findStaticModel(GetCodexTeamModels(), "test-next") != nil || findStaticModel(GetClaudeModels(), "replacement") != nil {
		t.Fatal("removing files failed to restore base catalog")
	}
}

func TestForkStaticOverrideDoesNotBecomeBase(t *testing.T) {
	isolateForkModels(t)
	if _, err := generalCatalogUpdater.publish([]byte(`{"meta":[{"id":"sample","context_length":100}]}`)); err != nil {
		t.Fatal(err)
	}
	dir := forkDirectory{path: t.TempDir()}
	path := filepath.Join(dir.path, "meta.json")
	if err := os.WriteFile(path, []byte(`{"meta":[{"id":"sample","context_length":200}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	if _, err := generalCatalogUpdater.publish([]byte(`{"claude":[{"id":"other"}]}`)); err != nil {
		t.Fatal(err)
	}
	if got := GetMetaModels(); len(got) != 1 || got[0].ContextLength != 200 {
		t.Fatal("override lost on partial refresh")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dir.reload(false)
	if got := GetMetaModels(); len(got) != 1 || got[0].ContextLength != 100 {
		t.Fatal("partial refresh promoted override into base")
	}
}
