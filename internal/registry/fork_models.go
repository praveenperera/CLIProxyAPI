package registry

import (
	"bytes"
	"fmt"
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
	mu         sync.Mutex
	base       staticModelsJSON
	clientBase []byte
	live       []forkCodexModel
	files      []forkDropIn
}

var forkModels forkCatalogs

func (catalogs *forkCatalogs) prepareStatic(parsed *staticModelsJSON) func() {
	catalogs.mu.Lock()
	if len(parsed.Meta) == 0 {
		parsed.Meta = catalogs.base.Meta
	}
	catalogs.base = *parsed
	*parsed = catalogs.staticSnapshot()
	return catalogs.mu.Unlock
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
	for _, tier := range paid {
		var additions []*ModelInfo
		for _, model := range catalogs.live {
			if !slices.ContainsFunc(*tier, func(base *ModelInfo) bool { return strings.EqualFold(base.ID, model.info.ID) }) {
				additions = append(additions, model.info)
			}
		}
		*tier = upsertModelInfos(*tier, additions...)
	}
	sections := forkSections(&data)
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
	change()
	if _, err := catalogs.publishClient(catalogs.clientBase, "runtime"); err != nil {
		log.Warn("could not update the Codex client catalog")
	}
	data := catalogs.staticSnapshot()
	modelsCatalogStore.mu.Lock()
	old := modelsCatalogStore.data
	data.ApplyCodexEffortUpdates(modelsCatalogStore.codex)
	modelsCatalogStore.data = &data
	modelsCatalogStore.mu.Unlock()
	changed := detectChangedProviders(old, &data)
	catalogs.mu.Unlock()
	notifyModelRefresh(changed)
}
