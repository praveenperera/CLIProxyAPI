package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// configured aliases have already resolved before the account catalog fallback
func lookupForkAccountModelCapability(auth *Auth, routeModel, upstreamModel string) (*registry.ModelInfo, bool) {
	if auth != nil {
		switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
		case "claude", "xai":
			route := thinking.ParseSuffix(strings.TrimSpace(routeModel)).ModelName
			upstream := thinking.ParseSuffix(strings.TrimSpace(upstreamModel)).ModelName
			info := registry.GetGlobalRegistry().ClientModelInfo(auth.ID, route, upstream)
			return info, info != nil
		}
	}
	return lookupCodexOAuthModelCapability(auth, upstreamModel)
}
