package registry

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

func parseForkCodexModel(raw []byte, version string) (forkCodexModel, error) {
	doc := ojson.NewDoc(raw)
	if strings.TrimSpace(doc.Get("base_instructions").String()) == "" {
		if err := doc.Set("base_instructions", doc.Get("model_messages.instructions_template").String()); err != nil {
			return forkCodexModel{}, err
		}
	}
	if strings.TrimSpace(doc.Get("minimal_client_version").String()) == "" {
		if err := doc.Set("minimal_client_version", version); err != nil {
			return forkCodexModel{}, err
		}
	}
	raw = doc.Bytes()
	wrapped := ojson.NewDocString(`{"models":[]}`)
	if err := wrapped.SetRawBytes("models.-1", raw); err != nil {
		return forkCodexModel{}, err
	}
	if err := ValidateCodexClientModelsJSON(wrapped.Bytes()); err != nil {
		return forkCodexModel{}, err
	}
	var entry map[string]any
	if err := json.Unmarshal(raw, &entry); err != nil {
		return forkCodexModel{}, err
	}
	slug := strings.TrimSpace(entry["slug"].(string))
	info := &ModelInfo{
		ID: slug, Object: "model", OwnedBy: "openai", Type: "openai",
		DisplayName: entry["display_name"].(string), Description: entry["description"].(string),
		ContextLength:       int(entry["context_window"].(float64)),
		SupportedParameters: []string{"tools"}, SupportedOutputModalities: []string{"text"},
		Thinking: &ThinkingSupport{},
	}
	for _, level := range entry["supported_reasoning_levels"].([]any) {
		info.Thinking.Levels = append(info.Thinking.Levels, level.(map[string]any)["effort"].(string))
	}
	for _, modality := range doc.Get("input_modalities").Array() {
		info.SupportedInputModalities = append(info.SupportedInputModalities, modality.String())
	}
	info.SupportConfigurationUpdate, _ = entry["supports_reasoning_effort_updates"].(bool)
	if search, ok := entry["supports_search_tool"].(bool); ok {
		info.NativeCapabilities = &NativeCapabilities{WebSearch: &search}
	}
	return forkCodexModel{info: info, raw: raw}, nil
}

func parseForkDropIn(raw []byte) (forkDropIn, error) {
	if !json.Valid(raw) {
		return forkDropIn{}, errors.New("invalid JSON")
	}
	if ojson.GetBytes(raw, "slug").Exists() {
		model, err := parseForkCodexModel(raw, forkCodexVersion())
		return forkDropIn{client: &model}, err
	}
	var sections map[string][]*ModelInfo
	if err := json.Unmarshal(raw, &sections); err != nil || len(sections) == 0 {
		return forkDropIn{}, errors.New("expected model arrays keyed by provider or tier")
	}
	known := forkSections(&staticModelsJSON{})
	for name, models := range sections {
		if known[name] == nil || len(models) == 0 {
			return forkDropIn{}, fmt.Errorf("unknown or empty section %q", name)
		}
		if err := validateModelSection(name, models); err != nil {
			return forkDropIn{}, err
		}
	}
	if sections["grok"] != nil && sections["xai"] != nil {
		return forkDropIn{}, errors.New("use grok or xai, not both")
	}
	return forkDropIn{static: sections}, nil
}

type forkFileStamp struct {
	modified time.Time
	size     int64
}

type forkDirectory struct {
	path string
	last map[string]forkFileStamp
}

func (dir *forkDirectory) reload(force bool) {
	entries, err := os.ReadDir(dir.path)
	if err != nil && !os.IsNotExist(err) {
		log.Warnf("cannot read extra models directory: %v", err)
		return
	}
	stamps := make(map[string]forkFileStamp)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir.path, entry.Name())); err == nil && info.Mode().IsRegular() {
			stamps[entry.Name()] = forkFileStamp{info.ModTime(), info.Size()}
		}
	}
	if !force && maps.Equal(dir.last, stamps) {
		return
	}
	var files []forkDropIn
	for _, entry := range entries {
		stamp, ok := stamps[entry.Name()]
		if !ok {
			continue
		}
		if stamp.size > maxCodexClientModelsSize {
			log.Warnf("extra model file %q exceeds size limit", entry.Name())
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir.path, entry.Name()))
		if err != nil {
			log.Warnf("cannot read extra model file %q", entry.Name())
			delete(stamps, entry.Name())
			continue
		}
		file, err := parseForkDropIn(raw)
		if err != nil {
			log.Warnf("skipping extra model file %q: %v", entry.Name(), err)
			continue
		}
		files = append(files, file)
	}
	dir.last = stamps
	forkModels.update(func() { forkModels.files = files })
}
