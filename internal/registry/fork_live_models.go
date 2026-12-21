package registry

import (
	"context"
	"errors"
	"maps"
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
	// ClaudeKey uses an API key at Anthropic
	ClaudeKey
	// ClaudeGateway uses a configured credential at a custom Claude endpoint
	ClaudeGateway
	// XAIChatProxy uses the Grok CLI identity on the official chat proxy
	XAIChatProxy
	// XAIOAuth uses the official API with an OAuth token
	XAIOAuth
	// XAIConfiguredAPI uses the account's explicit API endpoint with OAuth
	XAIConfiguredAPI
	// XAIKey uses a bearer API key on the configured endpoint
	XAIKey
)

// CatalogAccount keeps an enabled route even while its session cannot fetch
type CatalogAccount struct {
	Route CatalogRoute
	*CatalogSession
}

// CatalogSession supplies credentials and request settings for a single refresh
type CatalogSession struct {
	Token, ProxyURL, ClientVersion string
	Headers                        http.Header
	Transport                      func(context.Context) http.RoundTripper
}

// UsesClaudeOAuth matches the executor's handling of OAuth tokens in key entries
func (a CatalogAccount) UsesClaudeOAuth() bool {
	return a.Route.Mode == ClaudeOAuth || (a.CatalogSession != nil && strings.Contains(a.Token, "sk-ant-oat"))
}

func (route CatalogRoute) official() bool {
	switch route.Mode {
	case ClaudeOAuth, ClaudeKey:
		return route.BaseURL == "https://api.anthropic.com/v1"
	case XAIChatProxy, XAIOAuth, XAIKey, XAIConfiguredAPI:
		return route.BaseURL == "https://api.x.ai/v1" || route.BaseURL == "https://cli-chat-proxy.grok.com/v1"
	}
	return false
}

type forkCatalogAccountKey struct{}

type forkCatalogRequest struct {
	endpoint  string
	headers   http.Header
	transport func(context.Context) http.RoundTripper
}

func (a CatalogAccount) read(ctx context.Context, path string, headers http.Header) ([]byte, error) {
	base, err := url.Parse(a.Route.BaseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errors.New("invalid catalog endpoint")
	}
	switch a.Route.Mode {
	case ClaudeOAuth, ClaudeKey:
		if base.Host != "api.anthropic.com" {
			return nil, errors.New("unexpected Claude catalog host")
		}
	case XAIChatProxy:
		if base.Host != "cli-chat-proxy.grok.com" {
			return nil, errors.New("unexpected xAI CLI host")
		}
	case XAIOAuth:
		if base.Host != "api.x.ai" {
			return nil, errors.New("unexpected xAI OAuth host")
		}
	case ClaudeGateway, XAIKey, XAIConfiguredAPI:
	default:
		return nil, errors.New("unknown catalog mode")
	}
	if a.Route.Mode == ClaudeOAuth || a.Route.Mode == ClaudeKey {
		// the official protocol and transport own beta and compression negotiation
		custom := make(http.Header)
		for key, values := range a.Headers {
			custom[http.CanonicalHeaderKey(key)] = values
		}
		custom.Del("Accept-Encoding")
		maps.Copy(custom, headers)
		headers = custom
	} else {
		maps.Copy(headers, a.Headers)
	}
	return readForkCatalog(ctx, a.ProxyURL, forkCatalogRequest{endpoint: base.String() + path, headers: headers, transport: a.Transport})
}

func applyForkCatalogHeaders(req *http.Request, client *http.Client) {
	catalog, ok := req.Context().Value(forkCatalogAccountKey{}).(forkCatalogRequest)
	if !ok || req.URL.Scheme != "https" || req.URL.String() != catalog.endpoint {
		return
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if catalog.transport != nil {
		client.Transport = catalog.transport(req.Context())
	}
	req.Header = catalog.headers.Clone()
}

func readForkCatalog(ctx context.Context, proxy string, request forkCatalogRequest) ([]byte, error) {
	ctx = context.WithValue(withCatalogProxyURL(ctx, proxy), forkCatalogAccountKey{}, request)
	data, err := readCatalogSource(ctx, request.endpoint)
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
var forkAllEffortLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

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
		models := prev.forRoute(account.Route)
		if account.CatalogSession != nil {
			var fetched []*ModelInfo
			var err error
			switch provider {
			case "claude":
				fetched, err = fetchForkClaudeModels(ctx, account)
			case "xai":
				fetched, err = fetchForkXAIModels(ctx, account, models)
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Warnf("live %s catalog failed: %v", provider, err)
			} else {
				models = fetched
			}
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
	if provider == "claude" {
		// once Anthropic lists an ID it cannot become a legacy fallback on removal
		if forkModels.claudeAdvertised == nil {
			forkModels.claudeAdvertised = make(map[string]bool)
		}
		for _, account := range next {
			if account.route.official() {
				for _, model := range account.models {
					forkModels.claudeAdvertised[strings.ToLower(model.ID)] = true
				}
			}
		}
	}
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
func RunForkModels(ctx context.Context, configPath string, codex func() CodexCatalogSources, accounts func(string) []CatalogAccount) {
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
