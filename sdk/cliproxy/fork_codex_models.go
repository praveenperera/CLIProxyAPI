package cliproxy

import (
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (s *Service) forkCodexAccounts() []registry.CodexCatalogAccount {
	var pro, paid, other, free []registry.CodexCatalogAccount
	for _, account := range s.forkEnabledAccounts("codex") {
		if !forkCanFetch(account) || account.AuthKind() != coreauth.AuthKindOAuth {
			continue
		}
		access, _ := account.Metadata["access_token"].(string)
		if strings.TrimSpace(access) == "" {
			continue
		}
		accountID, _ := account.Metadata["account_id"].(string)
		candidate := registry.CodexCatalogAccount{AccessToken: strings.TrimSpace(access), AccountID: strings.TrimSpace(accountID), ProxyURL: s.forkProxyURL(account)}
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
