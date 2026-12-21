package cliproxy

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (s *Service) forkEnabledAccounts(provider string) []*coreauth.Auth {
	if s.coreManager == nil {
		return nil
	}
	ids := s.coreManager.IDsByProvider(provider)
	slices.Sort(ids)
	var accounts []*coreauth.Auth
	for _, id := range ids {
		account, ok := s.coreManager.GetByID(id)
		if !ok || account.Disabled || account.Status == coreauth.StatusDisabled {
			continue
		}
		accounts = append(accounts, account)
	}
	return accounts
}

func forkCanFetch(a *coreauth.Auth) bool {
	now := time.Now()
	if a.Unavailable || a.Status == coreauth.StatusError || a.RequiresSignIn || a.NextRetryAfter.After(now) ||
		a.RecoveryStageAt(now) == coreauth.RecoveryStageQuotaBlocked {
		return false
	}
	expires, known := a.OuterAccessTokenExpirationTime()
	return !known || expires.After(now)
}

func (s *Service) forkProxyURL(a *coreauth.Auth) string {
	return cmp.Or(strings.TrimSpace(a.ProxyURL), s.currentProxyURL())
}

func forkCatalogRoute(a *coreauth.Auth) registry.CatalogRoute {
	base := strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/")
	key := a.AuthKind() == coreauth.AuthKindAPIKey
	if strings.EqualFold(strings.TrimSpace(a.Provider), "claude") {
		base = cmp.Or(base, "https://api.anthropic.com")
		parsed, _ := url.Parse(base)
		firstParty := helps.IsAnthropicUpstreamURL(parsed)
		if firstParty {
			parsed.Host = "api.anthropic.com"
			base = parsed.String()
		}
		mode := registry.ClaudeOAuth
		if key || strings.TrimSpace(a.Attributes["api_key"]) != "" {
			mode = registry.ClaudeKey
			if !firstParty {
				mode = registry.ClaudeGateway
			}
		}
		return registry.CatalogRoute{ID: a.ID, Mode: mode, BaseURL: strings.TrimSuffix(base, "/v1") + "/v1"}
	}
	// keep the chat route in sync with xaiChatBaseURL, including file metadata
	if base == "" {
		raw, _ := a.Metadata["base_url"].(string)
		base = strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	base = cmp.Or(base, xai.DefaultAPIBaseURL)
	usingAPI, explicit := a.BoolOption("using_api")
	if !explicit {
		kind, _ := a.Metadata["auth_kind"].(string)
		usingAPI = !strings.EqualFold(cmp.Or(strings.TrimSpace(a.Attributes["auth_kind"]), strings.TrimSpace(kind)), coreauth.AuthKindOAuth)
	}
	mode := registry.XAIOAuth
	if key {
		mode = registry.XAIKey
	} else if explicit && usingAPI && base != xai.DefaultAPIBaseURL {
		mode = registry.XAIConfiguredAPI
	}
	if !usingAPI && (base == xai.DefaultAPIBaseURL || base == xai.CLIChatProxyBaseURL) {
		base = xai.CLIChatProxyBaseURL
		mode = registry.XAIChatProxy
	}
	return registry.CatalogRoute{ID: a.ID, Mode: mode, BaseURL: base}
}

func (s *Service) forkCatalogAccounts(provider string) []registry.CatalogAccount {
	var accounts []registry.CatalogAccount
	cfg := s.currentConfig()
	version := helps.GetXAIClientVersion()
	if provider == "claude" {
		version = helps.DefaultClaudeVersion(cfg)
	}
	for _, a := range s.forkEnabledAccounts(provider) {
		account := registry.CatalogAccount{Route: forkCatalogRoute(a)}
		access, _ := a.Metadata["access_token"].(string)
		token := cmp.Or(strings.TrimSpace(a.Attributes["api_key"]), strings.TrimSpace(access))
		if token != "" && forkCanFetch(a) {
			req := &http.Request{Header: make(http.Header)}
			util.ApplyCustomHeadersFromAttrs(req, a.Attributes)
			// the route owns the destination and authentication
			for _, name := range []string{"Host", "Proxy-Authorization", "Authorization", "X-Api-Key"} {
				req.Header.Del(name)
			}
			account.CatalogSession = &registry.CatalogSession{Token: token, ProxyURL: s.forkProxyURL(a), ClientVersion: version, Headers: req.Header}
			if provider == "claude" && account.UsesClaudeOAuth() {
				account.Transport = func(ctx context.Context) http.RoundTripper {
					return helps.NewUtlsHTTPClient(ctx, cfg, a, 0).Transport
				}
			}
		}
		accounts = append(accounts, account)
	}
	return accounts
}

func refreshForkModelsForAuths(updates []watcher.AuthUpdate) {
	for _, update := range updates {
		if update.Action == watcher.AuthUpdateActionDelete {
			registry.RequestForkModelRefresh()
			return
		}
		if update.Auth != nil {
			switch strings.ToLower(strings.TrimSpace(update.Auth.Provider)) {
			case "codex", "claude", "xai":
				registry.RequestForkModelRefresh()
				return
			}
		}
	}
}
