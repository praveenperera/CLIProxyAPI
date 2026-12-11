package models

import (
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func finalizeForkCodexCapabilities(entry, template map[string]any, info *registry.ModelInfo, version string, providers ProvidersForModelFunc) {
	comparison, ok := compareDottedVersions(version, "0.177.1")
	if ok && comparison >= 0 && info != nil && info.Type == "openai" && entry["slug"] == template["slug"] && isPureCodexProvider(stringModelValue(entry, "slug"), providers) {
		if !info.ExplicitInputModalities && slices.Equal(info.SupportedInputModalities, stringSliceValue(template["input_modalities"])) && len(info.SupportedInputModalities) > 0 {
			entry["input_modalities"] = cloneCodexClientModelValue(template["input_modalities"])
		}
		if !info.ExplicitThinking && info.Thinking != nil && matchesForkEfforts(entry, info.Thinking.Levels) {
			return
		}
	}
	sanitizeCodexClientReasoningMetadata(entry, version)
}

func matchesForkEfforts(entry map[string]any, levels []string) bool {
	efforts, _ := entry["supported_reasoning_levels"].([]any)
	if len(efforts) != len(levels) || len(levels) == 0 {
		return false
	}
	for index, raw := range efforts {
		level, _ := raw.(map[string]any)
		if level["effort"] != levels[index] {
			return false
		}
	}
	return true
}
