package cliproxy

import (
	"context"
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/xai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type forkCapabilityExecutor struct {
	coreauth.ProviderExecutor
	provider string
	account  string
	request  executor.Request
}

func (e *forkCapabilityExecutor) Identifier() string { return e.provider }

func (e *forkCapabilityExecutor) Execute(_ context.Context, a *coreauth.Auth, req executor.Request, opts executor.Options) (executor.Response, error) {
	e.account, e.request = a.ID, req
	from := e.provider
	if from == "xai" {
		from = "openai-response"
	}
	body, err := helps.ApplyRequestThinking(req.Payload, req, opts, from, e.provider, e.provider)
	return executor.Response{Payload: body}, err
}

func checkForkRequestCapabilities(t *testing.T, s *Service) {
	t.Helper()
	const adaptive = `{"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`
	const budget = `{"thinking":{"type":"enabled","budget_tokens":2048}}`
	const reasoning = `{"reasoning":{"effort":"high"}}`
	const noReasoning = `{"reasoning":{"effort":"none"}}`
	for _, test := range []struct {
		account, model, body, path, want string
		rich                             bool
	}{
		{"fork-ck", "allowed", adaptive, "output_config.effort", "high", true},
		{"fork-official", "claude-opus-9", adaptive, "output_config.effort", "high", true},
		{"fork-gateway", "claude-opus-9", budget, "thinking.budget_tokens", "2048", false},
		{"fork-gateway", "claude-disabled", budget, "thinking", "", false},
		{"fork-cli", "grok-shared", reasoning, "reasoning.effort", "high", true},
		{"fork-cli", "grok-shared", noReasoning, "reasoning.effort", "none", true},
		{"fork-api", "grok-shared", reasoning, "reasoning.effort", "high", false},
		{"fork-api", "grok-api-only", reasoning, "reasoning.effort", "high", false},
		{"fork-api", "grok-disabled", reasoning, "reasoning.effort", "", false},
	} {
		a, _ := s.coreManager.GetByID(test.account)
		for _, last := range []string{"fork-gateway", "fork-official", "fork-api", "fork-cli"} {
			other, _ := s.coreManager.GetByID(last)
			if other.Provider != a.Provider {
				continue
			}
			s.registerModelsForAuth(t.Context(), other)
			e := &forkCapabilityExecutor{provider: a.Provider}
			s.coreManager.RegisterExecutor(e)
			opts := executor.Options{Metadata: map[string]any{executor.PinnedAuthMetadataKey: a.ID}}
			resp, err := s.coreManager.Execute(t.Context(), []string{a.Provider}, executor.Request{Model: test.model, Payload: []byte(test.body)}, opts)
			if err != nil || e.account != a.ID {
				t.Fatalf("%s via %s: selected %q, err=%v", test.model, a.ID, e.account, err)
			}
			info, ok := coreauth.ResolvedModelInfo(e.request)
			if !ok || (info.Thinking != nil) != test.rich || test.rich && !slices.Contains(info.Thinking.Levels, "high") {
				t.Fatalf("%s via %s after %s: wrong capability %+v", test.model, a.ID, last, info)
			}
			if test.model == "allowed" && e.request.Model != "claude-opus-9" {
				t.Fatalf("alias resolved to %s", e.request.Model)
			}
			if got := ojson.GetBytes(resp.Payload, test.path); got.String() != test.want || got.Exists() != (test.want != "") {
				t.Fatalf("%s via %s after %s: unexpected payload %s", test.model, a.ID, last, resp.Payload)
			}
		}
	}
}
