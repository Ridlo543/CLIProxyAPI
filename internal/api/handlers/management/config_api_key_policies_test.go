package management

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/apikeypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func policiesTestHandler(t *testing.T, initial string) *Handler {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(cfg, path, nil)
}

func performJSON(h *Handler, method, path string, body any) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	} else {
		reader = strings.NewReader("")
	}
	ctx.Request = httptest.NewRequest(method, path, reader)
	switch {
	case strings.HasSuffix(path, "/api-key-policies") && method == http.MethodGet:
		h.GetAPIKeyPolicies(ctx)
	case strings.HasSuffix(path, "/api-key-policies") && method == http.MethodPut:
		h.PutAPIKeyPolicies(ctx)
	case strings.Contains(path, "import-models"):
		name := "vendor"
		parts := strings.Split(strings.TrimPrefix(path, "/openai-compatibility/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			name = parts[0]
		}
		ctx.Params = gin.Params{{Key: "name", Value: name}}
		h.ImportOpenAICompatModels(ctx)
	}
	return recorder
}

func TestAPIKeyPoliciesCRUDRoundtrip(t *testing.T) {
	h := policiesTestHandler(t, "port: 8317\napi-keys:\n  - sk-abcdefghij\n")
	put := performJSON(h, http.MethodPut, "/api-key-policies", []map[string]any{{
		"key":       "sk-abcdefghij",
		"models":    []string{"gpt-a"},
		"providers": []string{"codex"},
		"token-limit": map[string]any{
			"window": "daily",
			"limit":  100,
		},
	}})
	if put.Code != http.StatusOK {
		t.Fatalf("put status=%d body=%s", put.Code, put.Body.String())
	}
	get := performJSON(h, http.MethodGet, "/api-key-policies", nil)
	var payload struct {
		Policies []map[string]any `json:"api-key-policies"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Policies) != 1 || !strings.Contains(payload.Policies[0]["key"].(string), "hij") || strings.Contains(payload.Policies[0]["key"].(string), "sk-abcd") {
		t.Fatalf("masked list=%s", get.Body.String())
	}
	snapshot := apikeypolicy.Default().UsageSnapshot() // enforcer updated without error
	_ = snapshot
}

func TestImportModelsMergesAndSkips(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "new-model"},
			{"id": "existing"},
			{"id": "existing-alias"},
		}})
	}))
	defer upstream.Close()

	h := policiesTestHandler(t, "openai-compatibility:\n  - name: vendor\n    base-url: \""+upstream.URL+"\"\n    models:\n      - name: existing\n        alias: existing-alias\n    api-key-entries:\n      - api-key: secret\n")

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/vendor/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("auth header=%q", gotAuth)
	}
	var payload struct {
		Added      []string `json:"added"`
		Skipped    []string `json:"skipped"`
		AddedCount int      `json:"added_count"`
	}
	_ = json.Unmarshal(resp.Body.Bytes(), &payload)
	if payload.AddedCount != 1 || len(payload.Added) != 1 || payload.Added[0] != "new-model" || len(payload.Skipped) != 2 {
		t.Fatalf("payload=%s", resp.Body.String())
	}
}
func TestImportModelsSyncPrunesObsolete(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "beam-free"},
			{"id": "deepseek-v4.1-flash-free"},
		}})
	}))
	defer upstream.Close()

	// Initial config has obsolete x-preview-f-free and valid beam-free
	initial := "openai-compatibility:\n  - name: opencode-free\n    base-url: \"" + upstream.URL + "\"\n    models:\n      - name: x-preview-f-free\n      - name: beam-free\n"
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/opencode-free/import-models?prune=true&free_only=true", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	var payload struct {
		Added       []string `json:"added"`
		Pruned      []string `json:"pruned"`
		AddedCount  int      `json:"added_count"`
		PrunedCount int      `json:"pruned_count"`
	}
	_ = json.Unmarshal(resp.Body.Bytes(), &payload)
	if payload.AddedCount != 1 || len(payload.Added) != 1 || payload.Added[0] != "deepseek-v4.1-flash-free" {
		t.Fatalf("expected deepseek-v4.1-flash-free added, got: %v", payload.Added)
	}
	if payload.PrunedCount != 1 || len(payload.Pruned) != 1 || payload.Pruned[0] != "x-preview-f-free" {
		t.Fatalf("expected x-preview-f-free pruned, got: %v", payload.Pruned)
	}

	// Verify on-disk config has pruned x-preview-f-free
	data, _ := os.ReadFile(h.configFilePath)
	if strings.Contains(string(data), "x-preview-f-free") {
		t.Fatalf("obsolete model was not pruned from config: %s", data)
	}
	if !strings.Contains(string(data), "deepseek-v4.1-flash-free") {
		t.Fatalf("new model was not added to config: %s", data)
	}
}

func TestImportModelsUpstreamFailureLeavesConfigUntouched(t *testing.T) {
	failCount := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		failCount++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()

	initial := "openai-compatibility:\n  - name: vendor\n    base-url: \"" + upstream.URL + "\"\n"
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/vendor/import-models", nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	data, err := os.ReadFile(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "base-url: \""+upstream.URL+"\"") || strings.Contains(string(data), "models:") {
		t.Fatalf("config mutated on failure: %s", data)
	}
	if failCount == 0 {
		t.Fatal("upstream was not called")
	}
}

func TestImportModelsSyncsContextLength(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{
				"id":             "deepseek-v4.1-flash-1017",
				"context_length": 524288,
				"context_window": 524288,
			},
		}})
	}))
	defer upstream.Close()

	initial := "openai-compatibility:\n  - name: jerouter\n    base-url: \"" + upstream.URL + "\"\n    models:\n      - name: deepseek-v4.1-flash-1017\n        max-context-length: 128000\n"
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/jerouter/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	if len(h.cfg.OpenAICompatibility) == 0 || len(h.cfg.OpenAICompatibility[0].Models) == 0 {
		t.Fatal("expected models in config")
	}
	m := h.cfg.OpenAICompatibility[0].Models[0]
	if m.MaxContextLength != 524288 {
		t.Fatalf("expected MaxContextLength=524288, got %d", m.MaxContextLength)
	}
}

func TestImportModels_PreservesCustomJailbreakModelsAndExistingContext(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Upstream OpenCode returns bare models without context_length and without the custom jb model
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "deepseek-v4.1-flash-free"},
			{"id": "new-mimo-flash"},
		}})
	}))
	defer upstream.Close()

	initial := "openai-compatibility:\n  - name: opencode-jb\n    base-url: \"" + upstream.URL + "\"\n    models:\n      - name: deepseek-v4.1-flash-free\n        alias: deepseek-v4.1-flash-jb\n        max-context-length: 1000000\n      - name: custom-jb-model\n        max-context-length: 500000\n"
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/opencode-jb/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	var payload struct {
		Added   []string `json:"added"`
		Pruned  []string `json:"pruned"`
		Skipped []string `json:"skipped"`
	}
	_ = json.Unmarshal(resp.Body.Bytes(), &payload)

	// custom-jb-model and deepseek-v4.1-flash-free (with alias) must NOT be pruned!
	if len(payload.Pruned) > 0 {
		t.Fatalf("expected no models pruned, got pruned: %v", payload.Pruned)
	}

	// Verify in-memory config preserved context length and models
	models := h.cfg.OpenAICompatibility[0].Models
	modelMap := make(map[string]config.OpenAICompatibilityModel)
	for _, mod := range models {
		modelMap[mod.Name] = mod
	}

	jbModel, ok := modelMap["deepseek-v4.1-flash-free"]
	if !ok {
		t.Fatal("deepseek-v4.1-flash-free was removed!")
	}
	if jbModel.Alias != "deepseek-v4.1-flash-jb" {
		t.Fatalf("alias was lost: %q", jbModel.Alias)
	}
	if jbModel.MaxContextLength != 1000000 {
		t.Fatalf("context length was overwritten: %d", jbModel.MaxContextLength)
	}

	customModel, ok := modelMap["custom-jb-model"]
	if !ok {
		t.Fatal("custom-jb-model was removed by prune!")
	}
	if customModel.MaxContextLength != 500000 {
		t.Fatalf("custom model context length changed: %d", customModel.MaxContextLength)
	}

	if _, ok := modelMap["new-mimo-flash"]; ok {
		t.Fatal("new-mimo-flash should NOT be added to dedicated -jb provider!")
	}
}

func TestImportModels_UpstreamContextLengthAlwaysOverrides(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Upstream officially upgraded context to 2M (2097152)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{
				"id":             "deepseek-v4.1-flash-free",
				"context_length": 2097152,
			},
		}})
	}))
	defer upstream.Close()

	initial := "openai-compatibility:\n  - name: opencode-free\n    base-url: \"" + upstream.URL + "\"\n    models:\n      - name: deepseek-v4.1-flash-free\n        max-context-length: 1000000\n"
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/opencode-free/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	m := h.cfg.OpenAICompatibility[0].Models[0]
	if m.MaxContextLength != 2097152 {
		t.Fatalf("expected upstream context length 2097152 to override existing 1000000, got %d", m.MaxContextLength)
	}
}

func TestImportModels_SmartDependencyAndPinnedPruning(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Upstream only has deepseek-v4-flash. step-5 and step-3.7 are GONE!
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "deepseek-v4-flash"},
		}})
	}))
	defer upstream.Close()

	initial := `openai-compatibility:
  - name: jerouter
    base-url: "` + upstream.URL + `"
    models:
      - name: deepseek-v4-flash
      - name: deepseek-unrestricted
      - name: step-5-unrestricted
      - name: step-3.7-unrestricted
      - name: gemini-4-hydrogen
      - name: custom-pinned-model
        pinned: true
`
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/jerouter/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	var payload struct {
		Added   []string `json:"added"`
		Pruned  []string `json:"pruned"`
		Skipped []string `json:"skipped"`
	}
	_ = json.Unmarshal(resp.Body.Bytes(), &payload)

	// All unrestricted models not present in upstream must be pruned!
	prunedMap := make(map[string]bool)
	for _, p := range payload.Pruned {
		prunedMap[p] = true
	}
	if !prunedMap["step-5-unrestricted"] {
		t.Errorf("expected step-5-unrestricted to be pruned, got pruned: %v", payload.Pruned)
	}
	if !prunedMap["step-3.7-unrestricted"] {
		t.Errorf("expected step-3.7-unrestricted to be pruned, got pruned: %v", payload.Pruned)
	}
	if !prunedMap["deepseek-unrestricted"] {
		t.Errorf("expected deepseek-unrestricted to be pruned when absent in upstream!")
	}

	// gemini-4-hydrogen must be KEPT (global protected built-in)!
	if prunedMap["gemini-4-hydrogen"] {
		t.Errorf("gemini-4-hydrogen should NOT be pruned (global protected)!")
	}

	// custom-pinned-model must be KEPT (pinned: true)!
	if prunedMap["custom-pinned-model"] {
		t.Errorf("custom-pinned-model should NOT be pruned (pinned: true)!")
	}

	// Verify remaining models in memory
	remaining := make(map[string]bool)
	for _, m := range h.cfg.OpenAICompatibility[0].Models {
		remaining[m.Name] = true
	}
	if remaining["step-5-unrestricted"] || remaining["step-3.7-unrestricted"] || remaining["deepseek-unrestricted"] {
		t.Errorf("dead unrestricted models still present in config: %v", remaining)
	}
	if !remaining["gemini-4-hydrogen"] {
		t.Errorf("gemini-4-hydrogen missing from config")
	}
	if !remaining["custom-pinned-model"] {
		t.Errorf("custom-pinned-model missing from config")
	}
}

func TestImportModels_CloudflareUUIDVsNameResolution(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cloudflare returns result array with UUID id and @cf name
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]any{
				{
					"id":   "f9f2250b-1048-4a52-9910-d0bf976616a1",
					"name": "@cf/openai/gpt-oss-120b",
				},
				{
					"id":   "fe8904cf-e20e-4884-b829-ed7cec0a01cb",
					"name": "@cf/pipecat-ai/smart-turn-v2",
				},
			},
		})
	}))
	defer upstream.Close()

	initial := `openai-compatibility:
  - name: cloudflare-ai
    base-url: "` + upstream.URL + `/ai/v1"
    models: []
`
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/cloudflare-ai/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	models := h.cfg.OpenAICompatibility[0].Models
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}

	// Ensure models were registered with their @cf/ names, NOT UUIDs!
	expected := map[string]bool{
		"@cf/openai/gpt-oss-120b":      false,
		"@cf/pipecat-ai/smart-turn-v2": false,
	}
	for _, m := range models {
		if strings.Contains(m.Name, "-") && len(m.Name) == 36 && !strings.HasPrefix(m.Name, "@") {
			t.Errorf("model registered with raw UUID instead of name: %s", m.Name)
		}
		if _, ok := expected[m.Name]; ok {
			expected[m.Name] = true
		}
	}
	for k, found := range expected {
		if !found {
			t.Errorf("expected model %s not found in registered models", k)
		}
	}
}

func TestImportModels_StepFunMaxInputTokensAndVision(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{
				"id":                  "step-5-preview",
				"max_input_tokens":    1024000,
				"max_output_tokens":   64000,
				"enable_vision_input": true,
			},
			{
				"id":                  "step-3.5-flash",
				"max_input_tokens":    262144,
				"enable_vision_input": false,
			},
		}})
	}))
	defer upstream.Close()

	initial := "openai-compatibility:\n  - name: stepfun1\n    base-url: \"" + upstream.URL + "\"\n"
	h := policiesTestHandler(t, initial)

	resp := performJSON(h, http.MethodPost, "/openai-compatibility/stepfun1/import-models", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	models := h.cfg.OpenAICompatibility[0].Models
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
	if models[0].MaxContextLength != 1024000 || len(models[0].InputModalities) != 2 {
		t.Fatalf("unexpected step-5-preview metadata: %+v", models[0])
	}
	if models[1].MaxContextLength != 262144 || len(models[1].InputModalities) != 0 {
		t.Fatalf("unexpected step-3.5-flash metadata: %+v", models[1])
	}
}
