package cliproxy

import (
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (s *Service) forkCodexAccounts() []registry.CodexCatalogAccount {
	if s.coreManager == nil {
		return nil
	}
	var pro, paid, other, free []registry.CodexCatalogAccount
	ids := s.coreManager.IDsByProvider("codex")
	slices.Sort(ids)
	for _, id := range ids {
		account, ok := s.coreManager.GetByID(id)
		if !ok || account.Disabled || account.Unavailable || account.Status == coreauth.StatusDisabled || account.Status == coreauth.StatusError || account.AuthKind() != coreauth.AuthKindOAuth {
			continue
		}
		if expires, known := account.OuterAccessTokenExpirationTime(); known && !expires.After(time.Now()) {
			continue
		}
		access, _ := account.Metadata["access_token"].(string)
		if strings.TrimSpace(access) == "" {
			continue
		}
		accountID, _ := account.Metadata["account_id"].(string)
		proxyURL := strings.TrimSpace(account.ProxyURL)
		if proxyURL == "" {
			proxyURL = s.currentProxyURL()
		}
		candidate := registry.CodexCatalogAccount{AccessToken: strings.TrimSpace(access), AccountID: strings.TrimSpace(accountID), ProxyURL: proxyURL}
		plan := strings.TrimSpace(account.Attributes["plan_type"])
		if plan == "" {
			plan, _ = account.Metadata["plan_type"].(string)
		}
		switch strings.ToLower(strings.TrimSpace(plan)) {
		case "pro", "promax", "prolite":
			pro = append(pro, candidate)
		case "plus", "team", "business", "go", "enterprise":
			paid = append(paid, candidate)
		case "free":
			free = append(free, candidate)
		default:
			other = append(other, candidate)
		}
	}
	return slices.Concat(pro, paid, other, free)
}

func refreshForkModelsForAuths(updates []watcher.AuthUpdate) {
	for _, update := range updates {
		if update.Action == watcher.AuthUpdateActionDelete || (update.Auth != nil && strings.EqualFold(update.Auth.Provider, "codex")) {
			registry.RequestForkModelRefresh()
			return
		}
	}
}
