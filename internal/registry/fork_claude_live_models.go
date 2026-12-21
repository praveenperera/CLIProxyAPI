package registry

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

func fetchForkClaudeModels(ctx context.Context, a CatalogAccount) ([]*ModelInfo, error) {
	headers := make(http.Header)
	headers.Set("Accept", "application/json")
	headers.Set("Anthropic-Version", "2023-06-01")
	headers.Set("User-Agent", "claude-cli/"+a.ClientVersion+" (external, cli)")
	switch {
	case a.UsesClaudeOAuth():
		if a.Transport == nil {
			return nil, errors.New("missing Claude OAuth transport")
		}
		headers.Set("Authorization", "Bearer "+a.Token)
		headers.Set("Anthropic-Beta", "oauth-2025-04-20")
	case a.Route.Mode == ClaudeKey:
		headers.Set("X-Api-Key", a.Token)
	default:
		headers.Set("Authorization", "Bearer "+a.Token)
	}
	var models []*ModelInfo
	query := url.Values{"limit": {"100"}}
	for range 20 {
		raw, err := a.read(ctx, "/models?"+query.Encode(), headers)
		if err != nil {
			return nil, err
		}
		page, cursor, err := parseForkModels(raw, parseForkClaudeModel)
		if err != nil {
			return nil, err
		}
		for _, model := range page {
			if !a.Route.official() && !strings.HasPrefix(strings.ToLower(model.ID), "claude-") {
				continue
			}
			models = append(models, model)
		}
		if cursor == "" {
			if len(models) == 0 {
				return nil, errors.New("no Claude models on gateway")
			}
			return models, nil
		}
		if query.Get("after_id") == cursor {
			break
		}
		query.Set("after_id", cursor)
	}
	return nil, errors.New("incomplete Claude catalog")
}

type forkCapability struct {
	Supported bool `json:"supported"`
}

type forkClaudeModel struct {
	ID             string `json:"id"`
	DisplayName    string `json:"display_name"`
	CreatedAt      string `json:"created_at"`
	MaxInputTokens int    `json:"max_input_tokens"`
	MaxTokens      int    `json:"max_tokens"`
	Capabilities   struct {
		Image       forkCapability `json:"image_input"`
		ServerTools struct {
			Search *forkCapability `json:"web_search"`
		} `json:"server_tools"`
		Thinking struct {
			Supported *bool                     `json:"supported"`
			Types     map[string]forkCapability `json:"types"`
		} `json:"thinking"`
		Effort struct {
			Supported                     bool `json:"supported"`
			Low, Medium, High, XHigh, Max forkCapability
		} `json:"effort"`
	} `json:"capabilities"`
}

func parseForkClaudeModel(raw []byte) *ModelInfo {
	var entry forkClaudeModel
	if json.Unmarshal(raw, &entry) != nil || strings.TrimSpace(entry.ID) == "" || entry.MaxInputTokens < 0 || entry.MaxTokens < 0 {
		return nil
	}
	id := strings.TrimSpace(entry.ID)
	info := &ModelInfo{
		ID: id, Object: "model", Type: "claude", OwnedBy: "anthropic", DisplayName: cmp.Or(entry.DisplayName, id),
		ContextLength: entry.MaxInputTokens, MaxCompletionTokens: entry.MaxTokens,
		SupportedInputModalities: []string{"text"}, SupportedOutputModalities: []string{"text"},
	}
	if created, err := time.Parse(time.RFC3339, entry.CreatedAt); err == nil {
		info.Created = created.Unix()
	}
	caps := entry.Capabilities
	if caps.Image.Supported {
		info.SupportedInputModalities = append(info.SupportedInputModalities, "image")
	}
	if search := caps.ServerTools.Search; search != nil {
		info.NativeCapabilities = &NativeCapabilities{WebSearch: &search.Supported}
	}
	// unreported support uses the thinking pipeline's pass-through path
	info.UserDefined = caps.Thinking.Supported == nil
	if caps.Thinking.Supported != nil && *caps.Thinking.Supported {
		types := caps.Thinking.Types
		disabled, between := types["disabled"].Supported, types["between_tools"].Supported
		thinking := &ThinkingSupport{DynamicAllowed: types["adaptive"].Supported, ZeroAllowed: disabled || between, BetweenToolsAllowed: between}
		if !disabled && between {
			thinking.DisableType = "between_tools"
		}
		if types["enabled"].Supported {
			thinking.Min, thinking.Max = 1024, 128000
		}
		if e := caps.Effort; thinking.DynamicAllowed && e.Supported {
			for i, level := range []forkCapability{e.Low, e.Medium, e.High, e.XHigh, e.Max} {
				if level.Supported {
					thinking.Levels = append(thinking.Levels, forkEffortLevels[i])
				}
			}
		}
		info.Thinking = thinking
	}
	return info
}
