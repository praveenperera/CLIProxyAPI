package models

import (
	"sort"
	"strings"
)

// codex enforces a 1 MiB body cap on /models; reserve 32 KiB for downstream fields
const forkCodexCatalogBudget = (1 << 20) - (32 << 10)

func fitForkCodexCatalog(entries []map[string]any, clientVersion string) []map[string]any {
	return fitForkCodexCatalogWithin(entries, clientVersion, forkCodexCatalogBudget)
}

func fitForkCodexCatalogWithin(entries []map[string]any, clientVersion string, limit int) []map[string]any {
	if limit <= 0 || codexCatalogBytes(entries) <= limit {
		return entries
	}
	omitBaseInstructions := forkCanOmitBaseInstructions(clientVersion)
	// drop duplicate base_instructions on Codex >= 0.156.0 where model_messages carries the prompt
	if omitBaseInstructions {
		for _, entry := range entries {
			if hasForkInstructionsTemplate(entry) {
				delete(entry, "base_instructions")
			}
		}
		if codexCatalogBytes(entries) <= limit {
			return entries
		}
	}
	// drop plan metadata ignored by Codex clients
	for _, entry := range entries {
		delete(entry, "available_in_plans")
	}
	if codexCatalogBytes(entries) <= limit {
		return entries
	}
	// drop hidden models except codex-auto-review, which Codex references internally
	filtered := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if stringModelValue(entry, "visibility") == "hide" && !strings.EqualFold(stringModelValue(entry, "slug"), "codex-auto-review") {
			continue
		}
		filtered = append(filtered, entry)
	}
	entries = filtered
	if codexCatalogBytes(entries) <= limit {
		return entries
	}
	// compact lowest-priority models first so current flagship models keep full prompts
	for index := len(entries) - 1; index >= 0; index-- {
		if hasLargeForkInstructions(entries[index]) {
			useCompactCodexClientInstructions(entries[index])
			if omitBaseInstructions {
				delete(entries[index], "base_instructions")
			}
			if codexCatalogBytes(entries) <= limit {
				return entries
			}
		}
	}
	// keep the longest prefix of highest-priority models that fits within the cap
	if len(entries) <= 1 || codexCatalogBytes(entries) <= limit {
		return entries
	}
	keep := sort.Search(len(entries), func(count int) bool {
		return count > 0 && codexCatalogBytes(entries[:count]) > limit
	}) - 1
	if keep < 1 {
		keep = 1
	}
	return entries[:keep]
}

// older Codex builds require base_instructions in ModelInfo; only omit it once
// model_messages.instructions_template and the 1 MiB catalog cap apply (0.156.0+)
func forkCanOmitBaseInstructions(clientVersion string) bool {
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" {
		return true
	}
	cmp, ok := compareDottedVersions(clientVersion, "0.156.0")
	if !ok {
		return true
	}
	return cmp >= 0
}

func codexCatalogBytes(entries []map[string]any) int {
	body, err := MarshalCompact(map[string]any{"models": entries})
	if err != nil {
		return 0
	}
	return len(body)
}

func hasForkInstructionsTemplate(entry map[string]any) bool {
	messages, ok := entry["model_messages"].(map[string]any)
	if !ok {
		return false
	}
	return stringModelValue(messages, "instructions_template") != ""
}

func hasLargeForkInstructions(entry map[string]any) bool {
	if len(stringModelValue(entry, "base_instructions")) > len(codexClientFallbackInstructions) {
		return true
	}
	messages, ok := entry["model_messages"].(map[string]any)
	if !ok {
		return false
	}
	if len(stringModelValue(messages, "instructions_template")) > len(codexClientFallbackInstructions) {
		return true
	}
	return messages["confirmation_policies"] != nil
}
