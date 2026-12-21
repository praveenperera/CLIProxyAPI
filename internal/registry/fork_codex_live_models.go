package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const forkCodexModelsURL = "https://chatgpt.com/backend-api/codex/models"

func forkCodexVersion() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, _ := os.UserHomeDir()
		home = filepath.Join(userHome, ".codex")
	}
	data, _ := os.ReadFile(filepath.Join(home, "version.json"))
	var cached struct {
		Latest string `json:"latest_version"`
	}
	var major, minor, patch int
	if json.Unmarshal(data, &cached) == nil {
		if _, err := fmt.Sscanf(cached.Latest, "%d.%d.%d", &major, &minor, &patch); err == nil && major >= 0 && minor >= 0 && patch >= 0 && (major > 0 || minor >= 177) {
			return fmt.Sprintf("%d.%d.%d", major, minor, patch)
		}
	}
	return "0.177.1"
}

// CodexCatalogSources keeps the shared catalog while all enabled sessions are paused
type CodexCatalogSources struct {
	Ready  []CodexCatalogAccount
	Paused int
}

// CodexCatalogAccount supplies the current OAuth session for the native model catalog
type CodexCatalogAccount struct {
	AccessToken string
	AccountID   string
	ProxyURL    string
}

type forkCatalogStatus int

func (status forkCatalogStatus) Error() string {
	return fmt.Sprintf("catalog HTTP status %d", status)
}

func fetchForkCodexModels(ctx context.Context, account *CodexCatalogAccount) ([]forkCodexModel, error) {
	version := forkCodexVersion()
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+account.AccessToken)
	headers.Set("Originator", "codex_cli_rs")
	headers.Set("User-Agent", "codex_cli_rs/"+version)
	if account.AccountID != "" {
		headers.Set("ChatGPT-Account-Id", account.AccountID)
	}
	data, err := readForkCatalog(ctx, account.ProxyURL, forkCatalogRequest{endpoint: forkCodexModelsURL + "?client_version=" + version, headers: headers})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Models []json.RawMessage `json:"models"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return nil, errors.New("invalid catalog JSON")
	}
	var models []forkCodexModel
	for _, raw := range payload.Models {
		model, err := parseForkCodexModel(raw, version)
		if err == nil {
			models = append(models, model)
		}
	}
	if len(models) == 0 {
		return nil, errors.New("no usable models")
	}
	if len(models) < len(payload.Models) {
		log.Warnf("skipped %d invalid live Codex models", len(payload.Models)-len(models))
	}
	return models, nil
}

func refreshForkCodex(ctx context.Context, sources CodexCatalogSources) {
	accounts := sources.Ready
	if len(accounts) == 0 && sources.Paused == 0 {
		log.Warn("no active Codex OAuth account; using base and extra models")
		forkModels.update(func() { forkModels.live = nil })
		return
	}
	for index := range accounts {
		models, err := fetchForkCodexModels(ctx, &accounts[index])
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Warnf("live Codex catalog attempt %d of %d failed: %v", index+1, len(accounts), err)
			continue
		}
		forkModels.update(func() { forkModels.live = models })
		ids := make([]string, 0, len(models))
		for _, model := range models {
			ids = append(ids, model.info.ID)
		}
		log.Infof("live Codex catalog from chatgpt.com: %d models: %s", len(ids), strings.Join(ids, ", "))
		return
	}
}
