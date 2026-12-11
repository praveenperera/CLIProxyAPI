package models

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestForkNativeCapabilities(t *testing.T) {
	template := map[string]any{
		"slug": "native", "input_modalities": []any{"text", "audio"},
		"supported_reasoning_levels": []any{map[string]any{"effort": "low"}, map[string]any{"effort": "persistent"}},
		"default_reasoning_level":    "persistent",
	}
	for _, test := range []struct {
		version  string
		explicit bool
		mixed    bool
		want     int
	}{
		{"0.177.1", false, false, 2}, {"0.167.1", false, false, 1}, {"0.177.1", true, false, 1}, {"0.177.1", false, true, 1},
	} {
		info := &registry.ModelInfo{
			Type: "openai", ExplicitInputModalities: test.explicit, ExplicitThinking: test.explicit,
			SupportedInputModalities: []string{"text", "audio"}, Thinking: &registry.ThinkingSupport{Levels: []string{"low", "persistent"}},
		}
		entry := cloneCodexClientModelMap(template)
		entry["input_modalities"] = []any{"text"}
		providers := func(string) []string {
			if test.mixed {
				return []string{"codex", "claude"}
			}
			return []string{"codex"}
		}
		finalizeForkCodexCapabilities(entry, template, info, nil, test.version, providers)
		if len(stringSliceValue(entry["input_modalities"])) != test.want || len(entry["supported_reasoning_levels"].([]any)) != test.want {
			t.Fatalf("unexpected capabilities for %+v: %v", test, entry)
		}
	}

	// explicit payload modalities must not be overwritten by the template
	entry := cloneCodexClientModelMap(template)
	entry["input_modalities"] = []any{"text"}
	info := &registry.ModelInfo{
		Type: "openai", SupportedInputModalities: []string{"text", "audio"},
		Thinking: &registry.ThinkingSupport{Levels: []string{"low", "persistent"}},
	}
	finalizeForkCodexCapabilities(entry, template, info, map[string]any{"supportedInputModalities": []string{"text"}}, "0.177.1", func(string) []string { return []string{"codex"} })
	if len(stringSliceValue(entry["input_modalities"])) != 1 {
		t.Fatalf("payload supportedInputModalities overwritten: %v", entry["input_modalities"])
	}
}
