package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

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

// CodexCatalogAccount supplies the current OAuth session for the native model catalog
type CodexCatalogAccount struct {
	AccessToken string
	AccountID   string
	ProxyURL    string
}

type forkCatalogAccountKey struct{}

type forkCatalogStatus int

func (status forkCatalogStatus) Error() string {
	return fmt.Sprintf("catalog HTTP status %d", status)
}

func applyForkCatalogHeaders(req *http.Request, client *http.Client) {
	account, _ := req.Context().Value(forkCatalogAccountKey{}).(*CodexCatalogAccount)
	if account == nil || req.URL.Scheme != "https" || req.URL.Host != "chatgpt.com" || req.URL.Path != "/backend-api/codex/models" {
		return
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req.Header.Set("Authorization", "Bearer "+account.AccessToken)
	req.Header.Set("Originator", "codex_cli_rs")
	req.Header.Set("User-Agent", "codex_cli_rs/"+req.URL.Query().Get("client_version"))
	if account.AccountID != "" {
		req.Header.Set("ChatGPT-Account-Id", account.AccountID)
	}
}

func fetchForkCodexModels(ctx context.Context, account *CodexCatalogAccount) ([]forkCodexModel, error) {
	version := forkCodexVersion()
	ctx = context.WithValue(withCatalogProxyURL(ctx, account.ProxyURL), forkCatalogAccountKey{}, account)
	data, err := readCatalogSource(ctx, forkCodexModelsURL+"?client_version="+version)
	if err != nil {
		var status forkCatalogStatus
		if errors.As(err, &status) {
			return nil, status
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("catalog request failed")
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

var forkRefresh = make(chan struct{}, 1)

// RequestForkModelRefresh coalesces account and management changes without blocking callers
func RequestForkModelRefresh() {
	select {
	case forkRefresh <- struct{}{}:
	default:
	}
}

func refreshForkCodex(ctx context.Context, accounts []CodexCatalogAccount) {
	if len(accounts) == 0 {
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

// RunForkModels tracks local model files and the native Codex catalog for the service lifetime
func RunForkModels(ctx context.Context, configPath string, accounts func() []CodexCatalogAccount) {
	dir := forkDirectory{path: os.Getenv("CLIPROXY_EXTRA_MODELS_DIR")}
	if dir.path == "" {
		dir.path = filepath.Join(filepath.Dir(configPath), "extra-models")
	}
	catalogRuntime.Lock()
	local := catalogRuntime.local
	catalogRuntime.Unlock()
	files := time.NewTicker(3 * time.Second)
	defer files.Stop()
	periodic := time.NewTicker(10 * time.Minute)
	defer periodic.Stop()
	requests := make(chan struct{}, 1)
	if !local && accounts != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-requests:
					refreshForkCodex(ctx, accounts())
				}
			}
		}()
	}
	RequestForkModelRefresh()
	for {
		select {
		case <-ctx.Done():
			return
		case <-files.C:
			dir.reload(false)
			continue
		case <-periodic.C:
		case <-forkRefresh:
		}
		dir.reload(true)
		select {
		case requests <- struct{}{}:
		default:
		}
	}
}
