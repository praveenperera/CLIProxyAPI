package registry

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

// CatalogRoute identifies one account on one endpoint across token refreshes
type CatalogRoute struct {
	ID, BaseURL string
	Mode        CatalogMode
}

// CatalogMode selects the credential and wire protocol for a catalog
type CatalogMode uint8

const (
	// ClaudeOAuth uses Anthropic's OAuth beta
	ClaudeOAuth CatalogMode = iota + 1
	// ClaudeKey uses a Claude API key on the configured endpoint
	ClaudeKey
	// XAIChatProxy uses the Grok CLI identity on the official chat proxy
	XAIChatProxy
	// XAIOAuth uses the official API with an OAuth token
	XAIOAuth
	// XAIConfiguredAPI uses the account's explicit API endpoint with OAuth
	XAIConfiguredAPI
	// XAIKey uses a bearer API key on the configured endpoint
	XAIKey
)

// CatalogAccount supplies credentials only for the duration of a refresh
type CatalogAccount struct {
	Route                          CatalogRoute
	Token, ProxyURL, ClientVersion string
}

type forkCatalogAccountKey struct{}

type forkCatalogRequest struct {
	endpoint string
	headers  http.Header
}

func (a CatalogAccount) read(ctx context.Context, path string, headers http.Header) ([]byte, error) {
	base, err := url.Parse(a.Route.BaseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errors.New("invalid catalog endpoint")
	}
	switch a.Route.Mode {
	case ClaudeOAuth:
		if base.Host != "api.anthropic.com" {
			return nil, errors.New("unexpected Claude OAuth host")
		}
	case XAIChatProxy:
		if base.Host != "cli-chat-proxy.grok.com" {
			return nil, errors.New("unexpected xAI CLI host")
		}
	case XAIOAuth:
		if base.Host != "api.x.ai" {
			return nil, errors.New("unexpected xAI OAuth host")
		}
	case ClaudeKey, XAIKey, XAIConfiguredAPI:
	default:
		return nil, errors.New("unknown catalog mode")
	}
	return readForkCatalog(ctx, base.String()+path, a.ProxyURL, headers)
}

func applyForkCatalogHeaders(req *http.Request, client *http.Client) {
	catalog, ok := req.Context().Value(forkCatalogAccountKey{}).(forkCatalogRequest)
	if !ok || req.URL.Scheme != "https" || req.URL.String() != catalog.endpoint {
		return
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req.Header = catalog.headers.Clone()
}

func readForkCatalog(ctx context.Context, endpoint, proxy string, headers http.Header) ([]byte, error) {
	ctx = context.WithValue(withCatalogProxyURL(ctx, proxy), forkCatalogAccountKey{}, forkCatalogRequest{endpoint, headers})
	data, err := readCatalogSource(ctx, endpoint)
	if err != nil {
		var status forkCatalogStatus
		if errors.As(err, &status) {
			return nil, status
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("catalog request failed")
	}
	return data, nil
}

var forkEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

type forkCatalogPage struct {
	Data    []json.RawMessage `json:"data"`
	HasMore bool              `json:"has_more"`
	LastID  string            `json:"last_id"`
}

func parseForkModels(data []byte, parse func([]byte) *ModelInfo) ([]*ModelInfo, string, error) {
	var page forkCatalogPage
	if json.Unmarshal(data, &page) != nil {
		return nil, "", errors.New("invalid catalog JSON")
	}
	var models []*ModelInfo
	for _, raw := range page.Data {
		if model := parse(raw); model != nil {
			models = append(models, model)
		}
	}
	if len(models) == 0 {
		return nil, "", errors.New("no usable models")
	}
	if page.HasMore {
		if strings.TrimSpace(page.LastID) == "" {
			return nil, "", errors.New("missing catalog cursor")
		}
		return models, page.LastID, nil
	}
	return models, "", nil
}

type forkAccountModels struct {
	route  CatalogRoute
	models []*ModelInfo
}

type forkProviderModels []forkAccountModels

func (p forkProviderModels) forRoute(route CatalogRoute) []*ModelInfo {
	for _, account := range p {
		if account.route == route {
			return account.models
		}
	}
	return nil
}

func refreshForkProvider(ctx context.Context, provider string, accounts []CatalogAccount) {
	forkModels.mu.Lock()
	prev := forkModels.accounts[provider]
	forkModels.mu.Unlock()
	var next forkProviderModels
	for _, account := range accounts {
		var models []*ModelInfo
		var err error
		switch provider {
		case "claude":
			models, err = fetchForkClaudeModels(ctx, account)
		case "xai":
			models, err = fetchForkXAIModels(ctx, account)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Warnf("live %s catalog failed: %v", provider, err)
			models = prev.forRoute(account.Route)
		}
		if len(models) > 0 {
			next = append(next, forkAccountModels{account.Route, models})
		}
	}
	if ctx.Err() != nil || reflect.DeepEqual(prev, next) {
		return
	}
	forkModels.mu.Lock()
	if forkModels.accounts == nil {
		forkModels.accounts = make(map[string]forkProviderModels)
	}
	forkModels.accounts[provider] = next
	// account access can change even when the combined list is identical
	forkModels.publishStatic(provider)
}

var forkRefresh = make(chan struct{}, 1)

// RequestForkModelRefresh coalesces account and management changes without blocking callers
func RequestForkModelRefresh() {
	select {
	case forkRefresh <- struct{}{}:
	default:
	}
}

// RunForkModels tracks local files and independently refreshes each provider
func RunForkModels(ctx context.Context, configPath string, codex func() []CodexCatalogAccount, accounts func(string) []CatalogAccount) {
	dir := forkDirectory{path: os.Getenv("CLIPROXY_EXTRA_MODELS_DIR")}
	if dir.path == "" {
		dir.path = filepath.Join(filepath.Dir(configPath), "extra-models")
	}
	catalogRuntime.Lock()
	local := catalogRuntime.local
	catalogRuntime.Unlock()
	var workers []chan struct{}
	var running sync.WaitGroup
	defer running.Wait()
	start := func(refresh func()) {
		requests := make(chan struct{}, 1)
		workers = append(workers, requests)
		running.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case <-requests:
					refresh()
				}
			}
		})
	}
	if !local {
		if codex != nil {
			start(func() { refreshForkCodex(ctx, codex()) })
		}
		if accounts != nil {
			for _, provider := range []string{"claude", "xai"} {
				start(func() { refreshForkProvider(ctx, provider, accounts(provider)) })
			}
		}
	}
	files := time.NewTicker(3 * time.Second)
	defer files.Stop()
	periodic := time.NewTicker(10 * time.Minute)
	defer periodic.Stop()
	RequestForkModelRefresh()
	for {
		select {
		case <-ctx.Done():
			return
		case <-files.C:
			dir.reload(false)
			continue
		case <-periodic.C:
		case <-forkRefresh:
		}
		dir.reload(true)
		for _, requests := range workers {
			select {
			case requests <- struct{}{}:
			default:
			}
		}
	}
}
