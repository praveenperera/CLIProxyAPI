package registry

import (
	"net/http"
	"slices"
	"testing"
)

func TestForkOfficialCapabilitiesAcrossAccountOrder(t *testing.T) {
	cli := forkAccount(XAIChatProxy, "cli", forkCLIBase)
	api := forkAccount(XAIOAuth, "api", forkAPIBase)
	rich := parseForkXAIModel([]byte(`{"id":"grok-shared","supports_reasoning_effort":true,"reasoning_efforts":[{"value":"high"}],"supports_backend_search":true,"max_completion_tokens":50000,"input_modalities":["text"]}`))
	sparse := parseForkXAIModel([]byte(`{"id":"grok-shared","context_length":200000,"input_modalities":["text","image"],"output_modalities":["text"]}`))
	accounts := forkProviderModels{{cli.Route, []*ModelInfo{rich}}, {api.Route, []*ModelInfo{sparse}}}
	for range 2 {
		catalogs := forkCatalogs{accounts: map[string]forkProviderModels{"xai": accounts}}
		model := findStaticModel(catalogs.staticSnapshot().XAI, "grok-shared")
		if model == nil || model.Thinking == nil || model.UserDefined || !slices.Equal(model.Thinking.Levels, []string{"high"}) ||
			model.ContextLength != 200000 || model.MaxCompletionTokens != 50000 ||
			!slices.Equal(model.SupportedInputModalities, []string{"text", "image"}) || !slices.Equal(model.SupportedOutputModalities, []string{"text"}) ||
			model.NativeCapabilities == nil || model.NativeCapabilities.WebSearch == nil || !*model.NativeCapabilities.WebSearch {
			t.Fatalf("incomplete combined model %+v", model)
		}
		if sparse.Thinking != nil || !sparse.UserDefined || rich.ContextLength != 0 || len(rich.SupportedInputModalities) != 1 {
			t.Fatal("combined lookup changed the account definitions")
		}
		slices.Reverse(accounts)
	}
}

func TestForkXAIModalityFallback(t *testing.T) {
	isolateForkModels(t)
	api := forkAccount(XAIOAuth, "api", forkAPIBase)
	var phase string
	http.DefaultTransport = forkTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/models":
			return forkResponse(`{"data":[{"id":"grok-shared","context_length":200000}]}`), nil
		case "/v1/language-models":
			switch phase {
			case "initial":
				return forkResponse(`{"models":[{"id":"grok-shared","input_modalities":["text","image"],"output_modalities":["text","audio"]}]}`), nil
			case "omitted":
				return forkResponse(`{"models":[{"id":"other"}]}`), nil
			case "updated":
				return forkResponse(`{"models":[{"id":"grok-shared","input_modalities":["text"],"output_modalities":["text"]}]}`), nil
			}
			return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
		}
		t.Fatal("unexpected endpoint")
		return nil, nil
	})
	for _, phase = range []string{"initial", "outage", "omitted", "updated"} {
		refreshForkProvider(t.Context(), "xai", []CatalogAccount{api})
		m := findStaticModel(api.Route.Models(), "grok-shared")
		input, output := []string{"text", "image"}, []string{"text", "audio"}
		if phase == "updated" {
			input, output = []string{"text"}, []string{"text"}
		}
		if m == nil || !slices.Equal(m.SupportedInputModalities, input) || !slices.Equal(m.SupportedOutputModalities, output) {
			t.Fatalf("%s: unexpected modalities %+v", phase, m)
		}
	}
}

func TestForkXAIPreservesNoneAndMinimalEffort(t *testing.T) {
	cli := forkAccount(XAIChatProxy, "cli", forkCLIBase)
	api := forkAccount(XAIOAuth, "api", forkAPIBase)
	parsed := parseForkXAIModel([]byte(`{"id":"grok-flex","supports_reasoning_effort":true,"reasoning_efforts":[{"value":"none"},{"value":"minimal"},{"value":"low"},{"value":"high"}]}`))
	if parsed == nil || parsed.Thinking == nil || !parsed.Thinking.ZeroAllowed || !slices.Equal(parsed.Thinking.Levels, []string{"none", "minimal", "low", "high"}) {
		t.Fatalf("unexpected parsed thinking %+v", parsed)
	}
	other := parseForkXAIModel([]byte(`{"id":"grok-flex","supports_reasoning_effort":true,"reasoning_efforts":[{"value":"medium"}]}`))
	catalogs := forkCatalogs{accounts: map[string]forkProviderModels{"xai": {{cli.Route, []*ModelInfo{parsed}}, {api.Route, []*ModelInfo{other}}}}}
	merged := findStaticModel(catalogs.staticSnapshot().XAI, "grok-flex")
	if merged == nil || merged.Thinking == nil || !merged.Thinking.ZeroAllowed || !slices.Equal(merged.Thinking.Levels, []string{"none", "minimal", "low", "medium", "high"}) {
		t.Fatalf("unexpected merged thinking %+v", merged)
	}
}
