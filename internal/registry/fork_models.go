package registry

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

type forkCodexModel struct {
	info *ModelInfo
	raw  []byte
}

type forkDropIn struct {
	client *forkCodexModel
	static map[string][]*ModelInfo
}

type forkCatalogs struct {
	mu               sync.Mutex
	base             staticModelsJSON
	clientBase       []byte
	live             []forkCodexModel
	accounts         map[string]forkProviderModels
	claudeAdvertised map[string]bool
	files            []forkDropIn
}

var forkModels forkCatalogs

// a live entry can hide a base change from the combined catalog while an
// account without a live list still depends on that base entry
func forkBaseChanges(old, next staticModelsJSON) []string {
	var changed []string
	if !reflect.DeepEqual(old.Claude, next.Claude) {
		changed = append(changed, "claude")
	}
	if !reflect.DeepEqual(old.XAI, next.XAI) {
		changed = append(changed, "xai")
	}
	return changed
}

func (catalogs *forkCatalogs) prepareStatic(parsed *staticModelsJSON, changed *[]string) func() {
	catalogs.mu.Lock()
	if len(parsed.Meta) == 0 {
		parsed.Meta = catalogs.base.Meta
	}
	baseChanges := forkBaseChanges(catalogs.base, *parsed)
	catalogs.base = *parsed
	*parsed = catalogs.staticSnapshot()
	return func() {
		catalogs.mu.Unlock()
		// let the updater notify once, after it releases its own publication lock
		*changed = mergeProviderNames(*changed, baseChanges)
	}
}

func forkSections(data *staticModelsJSON) map[string]*[]*ModelInfo {
	return map[string]*[]*ModelInfo{
		"claude": &data.Claude, "gemini": &data.Gemini, "vertex": &data.Vertex,
		"aistudio": &data.AIStudio, "copilot": &data.Copilot, "kimi": &data.Kimi,
		"antigravity": &data.Antigravity, "devin": &data.Devin, "meta": &data.Meta,
		"xai": &data.XAI, "grok": &data.XAI, "codex-free": &data.CodexFree,
		"codex-team": &data.CodexTeam, "codex-plus": &data.CodexPlus, "codex-pro": &data.CodexPro,
	}
}

func (catalogs *forkCatalogs) staticSnapshot() staticModelsJSON {
	data := catalogs.base
	paid := []*[]*ModelInfo{&data.CodexTeam, &data.CodexPlus, &data.CodexPro}
	var codex []*ModelInfo
	for _, model := range catalogs.live {
		codex = append(codex, model.info)
	}
	for _, tier := range paid {
		*tier = addForkModels(*tier, codex)
	}
	sections := forkSections(&data)
	for provider, accounts := range catalogs.accounts {
		tier := sections[provider]
		*tier = addForkModels(*tier, accounts.officialModels())
	}
	// apply media defaults before local definitions, including for static lookups
	data.XAI = WithXAIBuiltins(data.XAI)
	for _, file := range catalogs.files {
		if file.client != nil {
			for _, tier := range paid {
				*tier = upsertModelInfos(*tier, file.client.info)
			}
		}
		for section, models := range file.static {
			tier := sections[section]
			*tier = upsertModelInfos(*tier, models...)
		}
	}
	return data
}

func (catalogs *forkCatalogs) withDevinFiles(models []*ModelInfo) []*ModelInfo {
	catalogs.mu.Lock()
	defer catalogs.mu.Unlock()
	for _, file := range catalogs.files {
		models = upsertModelInfos(models, file.static["devin"]...)
	}
	return models
}

func loadCodexClientModelsFromBytes(data []byte, source string) (bool, error) {
	forkModels.mu.Lock()
	defer forkModels.mu.Unlock()
	if err := ValidateCodexClientModelsJSON(data); err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}
	changed, err := forkModels.publishClient(data, source)
	if err == nil {
		forkModels.clientBase = bytes.Clone(data)
	}
	return changed, err
}

func (catalogs *forkCatalogs) publishClient(base []byte, source string) (bool, error) {
	doc := ojson.NewDoc(base)
	entries := doc.Get("models").Array()
	positions := make(map[string]int, len(entries))
	for index, entry := range entries {
		positions[strings.ToLower(entry.Get("slug").String())] = index
	}
	next := len(entries)
	put := func(model forkCodexModel, override bool) error {
		key := strings.ToLower(model.info.ID)
		path := "models.-1"
		if index, ok := positions[key]; ok {
			if !override {
				return nil
			}
			path = "models." + strconv.Itoa(index)
		} else {
			positions[key] = next
			next++
		}
		return doc.SetRawBytes(path, model.raw)
	}
	for _, model := range catalogs.live {
		if err := put(model, false); err != nil {
			return false, err
		}
	}
	for _, file := range catalogs.files {
		if file.client != nil {
			if err := put(*file.client, true); err != nil {
				return false, err
			}
		}
	}
	return storeCodexClientModelsFromBytes(doc.Bytes(), source)
}

func (catalogs *forkCatalogs) update(change func()) {
	catalogs.mu.Lock()
	oldBase, oldFiles := catalogs.base, catalogs.files
	change()
	if _, err := catalogs.publishClient(catalogs.clientBase, "runtime"); err != nil {
		log.Warn("could not update the Codex client catalog")
	}
	// identical definitions can still add or remove access on one route
	changed := forkBaseChanges(oldBase, catalogs.base)
	for _, provider := range []string{"claude", "xai"} {
		if !reflect.DeepEqual(forkOverrides(oldFiles, provider), forkOverrides(catalogs.files, provider)) {
			changed = append(changed, provider)
		}
	}
	catalogs.publishStatic(changed...)
}

func forkOverrides(files []forkDropIn, provider string) []*ModelInfo {
	var overrides []*ModelInfo
	for _, file := range files {
		overrides = append(overrides, file.static[provider]...)
		if provider == "xai" {
			overrides = append(overrides, file.static["grok"]...)
		}
	}
	return overrides
}

func (catalogs *forkCatalogs) publishStatic(routes ...string) {
	data := catalogs.staticSnapshot()
	modelsCatalogStore.mu.Lock()
	old := modelsCatalogStore.data
	data.ApplyCodexEffortUpdates(modelsCatalogStore.codex)
	modelsCatalogStore.data = &data
	modelsCatalogStore.mu.Unlock()
	changed := detectChangedProviders(old, &data)
	catalogs.mu.Unlock()
	notifyModelRefresh(mergeProviderNames(changed, routes))
}

func forkIDs(models []*ModelInfo) map[string]bool {
	ids := make(map[string]bool, len(models))
	for _, m := range models {
		ids[strings.ToLower(strings.TrimSpace(m.ID))] = true
	}
	return ids
}

func addForkModels(base, live []*ModelInfo) []*ModelInfo {
	if len(live) == 0 {
		return base
	}
	known := forkIDs(base)
	var missing []*ModelInfo
	for _, model := range live {
		if !known[strings.ToLower(model.ID)] {
			missing = append(missing, model)
		}
	}
	return upsertModelInfos(base, missing...)
}

// Models returns the account's own catalog before config aliases and exclusions
func (route CatalogRoute) Models() []*ModelInfo {
	forkModels.mu.Lock()
	defer forkModels.mu.Unlock()
	provider := "xai"
	base := forkModels.base.XAI
	if route.Mode == ClaudeOAuth || route.Mode == ClaudeKey || route.Mode == ClaudeGateway {
		provider = "claude"
		base = forkModels.base.Claude
	}
	accounts := forkModels.accounts[provider]
	live := accounts.forRoute(route)
	models := cloneModelInfos(base)
	if len(live) > 0 {
		// only official Claude routes retain unlisted legacy models
		allowed := forkIDs(live)
		legacy := provider == "claude" && route.official()
		models = slices.DeleteFunc(models, func(m *ModelInfo) bool {
			id := strings.ToLower(m.ID)
			return !allowed[id] && (!legacy || forkModels.claudeAdvertised[id])
		})
		models = addForkModels(models, live)
	}
	if provider == "xai" {
		models = WithXAIBuiltins(models)
	}
	for _, file := range forkModels.files {
		models = upsertModelInfos(models, file.static[provider]...)
		if provider == "xai" {
			models = upsertModelInfos(models, file.static["grok"]...)
		}
	}
	return models
}
