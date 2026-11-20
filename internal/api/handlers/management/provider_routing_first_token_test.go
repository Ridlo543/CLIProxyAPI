package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func providerRoutingTestHandler(t *testing.T, initial string) (*Handler, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(cfg, path, nil), path
}

func putProviderRouting(h *Handler, name, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPut, "/routing/providers/"+name, strings.NewReader(body))
	context.Request.Header.Set("Content-Type", "application/json")
	context.Params = gin.Params{{Key: "name", Value: name}}
	h.PutProviderRouting(context)
	return recorder
}

// A provider's first-token ceiling must be settable through the management API and
// must survive an unrelated later PUT. Before this, the handler ignored the field and
// its "delete when empty" check omitted it, so any PUT silently dropped the override.
func TestPutProviderRouting_FirstTokenTimeoutPersists(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, path := providerRoutingTestHandler(t, "port: 8317\n")

	resp := putProviderRouting(h, "antigravity", `{"first-token-timeout":"75s"}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", resp.Code, resp.Body.String())
	}
	got := h.cfg.Routing.Providers["antigravity"].FirstTokenTimeout
	if got != "75s" {
		t.Fatalf("in-memory first-token-timeout = %q, want 75s", got)
	}

	reloaded, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("reloaded config is invalid: %v", err)
	}
	if got := reloaded.Routing.Providers["antigravity"].FirstTokenTimeout; got != "75s" {
		t.Fatalf("persisted first-token-timeout = %q, want 75s", got)
	}

	// Unrelated follow-up write must not drop the ceiling.
	if resp := putProviderRouting(h, "antigravity", `{"sticky":2}`); resp.Code != http.StatusOK {
		t.Fatalf("second PUT status = %d body=%s", resp.Code, resp.Body.String())
	}
	if got := h.cfg.Routing.Providers["antigravity"].FirstTokenTimeout; got != "75s" {
		t.Fatalf("first-token-timeout after unrelated PUT = %q, want 75s", got)
	}
}

func TestPutProviderRouting_RejectsInvalidFirstTokenTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, _ := providerRoutingTestHandler(t, "port: 8317\n")

	resp := putProviderRouting(h, "antigravity", `{"first-token-timeout":"soon"}`)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("invalid duration status = %d, want 400 body=%s", resp.Code, resp.Body.String())
	}
	if _, ok := h.cfg.Routing.Providers["antigravity"]; ok {
		t.Fatal("invalid duration must not create a provider override")
	}
}