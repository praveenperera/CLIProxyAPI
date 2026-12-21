package registry

import (
	"slices"
	"strings"
)

// ClientModelInfo returns a private copy of the selected account's registered
// capabilities, including any prefix or alias applied during registration
func (r *ModelRegistry) ClientModelInfo(clientID string, ids ...string) *ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	models := r.clientModelInfos[clientID]
	for _, id := range ids {
		if info := models[id]; info != nil {
			return cloneModelInfo(info)
		}
		for _, key := range r.clientModels[clientID] {
			if strings.EqualFold(key, id) && models[key] != nil {
				return cloneModelInfo(models[key])
			}
		}
	}
	return nil
}

// shared lookups need the union of official capabilities, while execution
// uses the original account definitions
func (accounts forkProviderModels) officialModels() []*ModelInfo {
	byID := make(map[string]*ModelInfo)
	var models []*ModelInfo
	for _, account := range accounts {
		if !account.route.official() {
			continue
		}
		for _, entry := range account.models {
			key := strings.ToLower(entry.ID)
			if existing := byID[key]; existing != nil {
				mergeForkCapabilities(existing, entry)
				continue
			}
			model := cloneModelInfo(entry)
			byID[key] = model
			models = append(models, model)
		}
	}
	return models
}

func mergeForkCapabilities(dst, src *ModelInfo) {
	dst.ContextLength = max(dst.ContextLength, src.ContextLength)
	dst.MaxCompletionTokens = max(dst.MaxCompletionTokens, src.MaxCompletionTokens)
	dst.SupportedInputModalities = forkUnion(dst.SupportedInputModalities, src.SupportedInputModalities)
	dst.SupportedOutputModalities = forkUnion(dst.SupportedOutputModalities, src.SupportedOutputModalities)
	if caps := src.NativeCapabilities; caps != nil && caps.WebSearch != nil {
		if dst.NativeCapabilities == nil || dst.NativeCapabilities.WebSearch == nil || *caps.WebSearch {
			dst.NativeCapabilities = cloneModelInfo(src).NativeCapabilities
		}
	}
	dst.UserDefined = dst.UserDefined && src.UserDefined
	if src.Thinking == nil {
		return
	}
	if dst.Thinking == nil {
		dst.Thinking = cloneModelInfo(src).Thinking
		return
	}
	a, b := dst.Thinking, src.Thinking
	if a.Min == 0 || (b.Min > 0 && b.Min < a.Min) {
		a.Min = b.Min
	}
	a.Max = max(a.Max, b.Max)
	a.DynamicAllowed = a.DynamicAllowed || b.DynamicAllowed
	a.BetweenToolsAllowed = a.BetweenToolsAllowed || b.BetweenToolsAllowed
	if b.ZeroAllowed && (!a.ZeroAllowed || b.DisableType == "") {
		a.DisableType = b.DisableType
	}
	a.ZeroAllowed = a.ZeroAllowed || b.ZeroAllowed
	levels := forkUnion(a.Levels, b.Levels)
	a.Levels = nil
	for _, level := range forkAllEffortLevels {
		if slices.Contains(levels, level) {
			a.Levels = append(a.Levels, level)
		}
	}
}

func forkUnion(dst, src []string) []string {
	for _, value := range src {
		if !slices.Contains(dst, value) {
			dst = append(dst, value)
		}
	}
	return dst
}
