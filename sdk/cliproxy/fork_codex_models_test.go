package cliproxy

import (
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestForkCodexAccount(t *testing.T) {
	service := &Service{coreManager: coreauth.NewManager(nil, nil, nil)}
	register := func(account *coreauth.Auth) {
		t.Helper()
		account.Provider = "codex"
		if _, err := service.coreManager.Register(t.Context(), account); err != nil {
			t.Fatal(err)
		}
	}
	register(&coreauth.Auth{ID: "disabled", Disabled: true, Metadata: map[string]any{"access_token": "disabled"}})
	register(&coreauth.Auth{ID: "expired", Metadata: map[string]any{"access_token": "expired", "expired": "2000-01-01T00:00:00Z"}})
	register(&coreauth.Auth{ID: "key", Attributes: map[string]string{"api_key": "example"}, Metadata: map[string]any{"access_token": "key"}})
	register(&coreauth.Auth{ID: "unavailable", Unavailable: true, Metadata: map[string]any{"access_token": "unavailable"}})
	if sources := service.forkCodexAccounts(); len(sources.Ready) != 0 || sources.Paused != 2 {
		t.Fatal("selected an inactive or API key account")
	}
	register(&coreauth.Auth{ID: "free", Attributes: map[string]string{"plan_type": "free"}, Metadata: map[string]any{"access_token": "free"}})
	register(&coreauth.Auth{ID: "a-plus", Attributes: map[string]string{"plan_type": "plus"}, Metadata: map[string]any{"access_token": "plus"}})
	register(&coreauth.Auth{ID: "paid", ProxyURL: " direct ", Metadata: map[string]any{"plan_type": " ProLite ", "access_token": "paid", "account_id": " example "}})
	selected := service.forkCodexAccounts().Ready
	if len(selected) != 3 || selected[0].AccessToken != "paid" || selected[0].AccountID != "example" || selected[0].ProxyURL != "direct" || selected[1].AccessToken != "plus" || selected[2].AccessToken != "free" {
		t.Fatal("expected the paid account with its own proxy and account header")
	}
}
