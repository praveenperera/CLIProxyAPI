package cliproxy

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (s *Service) forkActiveAccounts(provider string) []*coreauth.Auth {
	if s.coreManager == nil {
		return nil
	}
	ids := s.coreManager.IDsByProvider(provider)
	slices.Sort(ids)
	var accounts []*coreauth.Auth
	for _, id := range ids {
		account, ok := s.coreManager.GetByID(id)
		if !ok || account.Disabled || account.Unavailable || account.Status == coreauth.StatusDisabled || account.Status == coreauth.StatusError {
			continue
		}
		if expires, known := account.OuterAccessTokenExpirationTime(); known && !expires.After(time.Now()) {
			continue
		}
		accounts = append(accounts, account)
	}
	return accounts
}

func (s *Service) forkProxyURL(a *coreauth.Auth) string {
	return cmp.Or(strings.TrimSpace(a.ProxyURL), s.currentProxyURL())
}

func forkCatalogRoute(a *coreauth.Auth) registry.CatalogRoute {
	base := strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/")
	key := a.AuthKind() == coreauth.AuthKindAPIKey
	if strings.EqualFold(strings.TrimSpace(a.Provider), "claude") {
		mode := registry.ClaudeOAuth
		if key {
			mode = registry.ClaudeKey
		}
		base = cmp.Or(base, "https://api.anthropic.com")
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
	version := helps.GetXAIClientVersion()
	if provider == "claude" {
		version = helps.DefaultClaudeVersion(s.currentConfig())
	}
	for _, a := range s.forkActiveAccounts(provider) {
		var token string
		switch a.AuthKind() {
		case coreauth.AuthKindAPIKey:
			token = a.Attributes["api_key"]
		case coreauth.AuthKindOAuth:
			token, _ = a.Metadata["access_token"].(string)
		}
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		accounts = append(accounts, registry.CatalogAccount{Route: forkCatalogRoute(a), Token: token, ProxyURL: s.forkProxyURL(a), ClientVersion: version})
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
