package models

import (
	"fmt"
	"strings"
	"testing"
)

func TestForkCodexCatalogStaysUnderOneMiBWithLargeCatalog(t *testing.T) {
	// simulate all embedded template models plus ~90 non-Codex models exceeding 1 MiB
	ids := []string{
		"gpt-6-chat-thinking",
		"gpt-6.2-sol",
		"gpt-6.2-astra",
		"gpt-6.1-terra",
		"gpt-reserve",
		"gpt-6.1-sol",
		"gpt-6-astra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"codex-auto-review",
		"gpt-5.5",
	}
	for index := 0; index < 90; index++ {
		ids = append(ids, fmt.Sprintf("custom-model-%d", index))
	}
	available := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		available = append(available, map[string]any{"id": id})
	}

	resp := BuildResponseForClient(available, nil, false, "0.177.1")
	body, err := MarshalCompact(resp)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if len(body) > forkCodexCatalogBudget {
		t.Fatalf("catalog size = %d bytes, want <= %d", len(body), forkCodexCatalogBudget)
	}
	entries, _ := resp["models"].([]map[string]any)
	if len(entries) != len(ids) {
		t.Fatalf("model count = %d, want %d (deduplicating base_instructions should keep all models)", len(entries), len(ids))
	}
	var flagship map[string]any
	for _, entry := range entries {
		if stringModelValue(entry, "slug") == "gpt-6.2-astra" {
			flagship = entry
			break
		}
	}
	if flagship == nil {
		t.Fatal("missing flagship gpt-6.2-astra in compacted catalog")
	}
	if _, exists := flagship["base_instructions"]; exists {
		t.Fatal("expected duplicate base_instructions to be stripped when over budget")
	}
	messages, _ := flagship["model_messages"].(map[string]any)
	if len(stringModelValue(messages, "instructions_template")) < 1000 {
		t.Fatal("expected model_messages.instructions_template to stay intact on flagship model")
	}
}

func TestForkCodexCatalogPreservesBaseInstructionsForOlderClients(t *testing.T) {
	bigPrompt := strings.Repeat("x", 1200)
	makeEntry := func(slug string, priority int) map[string]any {
		return map[string]any{
			"slug":               slug,
			"visibility":         "list",
			"priority":           priority,
			"available_in_plans": []any{"plus", "pro"},
			"base_instructions":  bigPrompt,
			"model_messages": map[string]any{
				"instructions_template": bigPrompt,
			},
		}
	}

	entries := []map[string]any{
		makeEntry("flagship", 1),
		makeEntry("legacy", 2),
	}

	got := fitForkCodexCatalogWithin(entries, "0.140.0", 3600)
	if size := codexCatalogBytes(got); size > 3600 {
		t.Fatalf("compacted size = %d, want <= 3600", size)
	}
	if len(got) != 2 {
		t.Fatalf("model count = %d, want 2", len(got))
	}
	for _, entry := range got {
		if stringModelValue(entry, "base_instructions") == "" {
			t.Fatalf("older client lost required base_instructions on %q", stringModelValue(entry, "slug"))
		}
	}
	if stringModelValue(got[0], "base_instructions") != bigPrompt {
		t.Fatal("expected flagship model to keep full base_instructions on older clients")
	}
	if stringModelValue(got[1], "base_instructions") != codexClientFallbackInstructions {
		t.Fatalf("legacy base_instructions = %q, want fallback", stringModelValue(got[1], "base_instructions"))
	}
}

func TestForkCodexCatalogProgressivePasses(t *testing.T) {
	bigPrompt := strings.Repeat("x", 1200)
	makeEntry := func(slug, visibility string, priority int) map[string]any {
		return map[string]any{
			"slug":               slug,
			"visibility":         visibility,
			"priority":           priority,
			"available_in_plans": []any{"plus", "pro", "team", "enterprise"},
			"base_instructions":  bigPrompt,
			"model_messages": map[string]any{
				"instructions_template": bigPrompt,
			},
		}
	}

	entries := []map[string]any{
		makeEntry("flagship", "list", 1),
		makeEntry("legacy", "list", 2),
		makeEntry("codex-auto-review", "hide", 3),
		makeEntry("hidden-extra", "hide", 4),
	}

	// budget small enough to require dropping duplicate base_instructions, available_in_plans, hidden-extra, and compacting codex-auto-review and legacy
	got := fitForkCodexCatalogWithin(entries, "0.177.1", 2200)
	if size := codexCatalogBytes(got); size > 2200 {
		t.Fatalf("compacted size = %d, want <= 2200", size)
	}
	slugs := make(map[string]map[string]any, len(got))
	for _, entry := range got {
		slugs[stringModelValue(entry, "slug")] = entry
	}
	if _, ok := slugs["hidden-extra"]; ok {
		t.Fatal("expected non-essential hidden model to be dropped")
	}
	if _, ok := slugs["codex-auto-review"]; !ok {
		t.Fatal("expected codex-auto-review to be preserved")
	}
	flagship := slugs["flagship"]
	if flagship == nil {
		t.Fatal("expected flagship model to be preserved")
	}
	if _, exists := flagship["available_in_plans"]; exists {
		t.Fatal("expected available_in_plans to be stripped")
	}
	flagshipMessages, _ := flagship["model_messages"].(map[string]any)
	if stringModelValue(flagshipMessages, "instructions_template") != bigPrompt {
		t.Fatal("expected highest-priority model to keep its full instructions_template")
	}
	legacyMessages, _ := slugs["legacy"]["model_messages"].(map[string]any)
	if stringModelValue(legacyMessages, "instructions_template") != codexClientFallbackInstructions {
		t.Fatal("expected lower-priority model instructions to be compacted before flagship")
	}
}
