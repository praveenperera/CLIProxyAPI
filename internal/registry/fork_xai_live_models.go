package registry

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
)

func fetchForkXAIModels(ctx context.Context, a CatalogAccount, previous []*ModelInfo) ([]*ModelInfo, error) {
	headers := make(http.Header)
	headers.Set("User-Agent", "xai-grok-workspace/"+a.ClientVersion)
	headers.Set("Authorization", "Bearer "+a.Token)
	headers.Set("Accept", "application/json")
	headers.Set("Content-Type", "application/json")
	if a.Route.Mode == XAIChatProxy {
		headers.Set("X-XAI-Token-Auth", "xai-grok-cli")
		headers.Set("X-Grok-Client-Version", a.ClientVersion)
		headers.Set("X-Grok-Client-Identifier", "grok-shell")
		headers.Set("X-Authenticateresponse", "authenticate-response")
	}
	data, err := a.read(ctx, "/models", headers)
	if err != nil {
		return nil, err
	}
	models, cursor, err := parseForkModels(data, parseForkXAIModel)
	if err != nil {
		return nil, err
	}
	if cursor != "" {
		return nil, errors.New("incomplete xAI catalog")
	}
	if a.Route.BaseURL == "https://api.x.ai/v1" {
		// the API lists modalities separately and may omit non-language models
		if extra, errExtra := a.read(ctx, "/language-models", headers); errExtra == nil {
			applyForkXAIModalities(models, extra)
		}
	}
	for _, model := range models {
		// the optional endpoint may fail or return a partial list
		fallback := forkXAIModalities{Input: []string{"text"}, Output: []string{"text"}}
		if prior := findStaticModel(previous, model.ID); prior != nil {
			fallback = forkXAIModalities{Input: prior.SupportedInputModalities, Output: prior.SupportedOutputModalities}
		}
		if len(model.SupportedInputModalities) == 0 {
			model.SupportedInputModalities = fallback.Input
		}
		if len(model.SupportedOutputModalities) == 0 {
			model.SupportedOutputModalities = fallback.Output
		}
	}
	return models, nil
}

type forkXAIModalities struct {
	Input  []string `json:"input_modalities"`
	Output []string `json:"output_modalities"`
}

func (m forkXAIModalities) apply(info *ModelInfo) {
	if len(m.Input) > 0 {
		info.SupportedInputModalities = m.Input
	}
	if len(m.Output) > 0 {
		info.SupportedOutputModalities = m.Output
	}
}

func applyForkXAIModalities(models []*ModelInfo, raw []byte) {
	var extra struct {
		Models []struct {
			ID string `json:"id"`
			forkXAIModalities
		} `json:"models"`
	}
	if json.Unmarshal(raw, &extra) != nil {
		return
	}
	for _, entry := range extra.Models {
		if model := findStaticModel(models, entry.ID); model != nil {
			entry.apply(model)
		}
	}
}

func parseForkXAIModel(raw []byte) *ModelInfo {
	var entry struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		DisplayName   string `json:"display_name"`
		Description   string `json:"description"`
		Created       int64  `json:"created"`
		ContextLength int    `json:"context_length"`
		ContextWindow int    `json:"context_window"`
		MaxTokens     int    `json:"max_completion_tokens"`
		Search        *bool  `json:"supports_backend_search"`
		Reasoning     *bool  `json:"supports_reasoning_effort"`
		Efforts       []struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		} `json:"reasoning_efforts"`
		forkXAIModalities
	}
	if json.Unmarshal(raw, &entry) != nil || strings.TrimSpace(entry.ID) == "" || entry.ContextLength < 0 || entry.ContextWindow < 0 || entry.MaxTokens < 0 {
		return nil
	}
	id := strings.TrimSpace(entry.ID)
	info := &ModelInfo{
		ID: id, Name: id, Object: "model", Type: "xai", OwnedBy: "xai",
		DisplayName: cmp.Or(entry.DisplayName, entry.Name, id), Description: entry.Description, Created: entry.Created,
		ContextLength: cmp.Or(entry.ContextLength, entry.ContextWindow), MaxCompletionTokens: entry.MaxTokens,
	}
	entry.apply(info)
	if entry.Search != nil {
		info.NativeCapabilities = &NativeCapabilities{WebSearch: entry.Search}
	}
	if entry.Reasoning == nil || *entry.Reasoning {
		var levels []string
		for _, effort := range entry.Efforts {
			levels = append(levels, strings.ToLower(strings.TrimSpace(cmp.Or(effort.Value, effort.ID))))
		}
		for _, level := range forkAllEffortLevels {
			if slices.Contains(levels, level) {
				if info.Thinking == nil {
					info.Thinking = &ThinkingSupport{}
				}
				info.Thinking.Levels = append(info.Thinking.Levels, level)
				if level == "none" {
					info.Thinking.ZeroAllowed = true
				}
			}
		}
		info.UserDefined = info.Thinking == nil
	}
	return info
}
