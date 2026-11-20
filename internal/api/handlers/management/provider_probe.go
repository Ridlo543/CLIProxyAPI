package management

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type probeProviderRequest struct {
	Kind    string `json:"kind"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

// ProbeProvider verifies a provider connection from the ROUTER HOST so the
// control panel never fights browser CORS. It performs a cheap authenticated
// GET of the provider's model listing:
//
//	openai-compat → GET {base-url}/models            (Authorization: Bearer)
//	anthropic     → GET {base-url}/v1/models         (x-api-key + version)
//
// POST /v0/management/provider-probe  body: {"kind","base_url","api_key"}
//
// The response is always HTTP 200 with an {"ok": bool, ...} envelope so the
// UI can render a single human-readable verdict; only malformed requests get
// a 400. Read-only: nothing is persisted.
func (h *Handler) ProbeProvider(c *gin.Context) {
	var req probeProviderRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid request body"})
		return
	}

	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	apiKey := strings.TrimSpace(req.APIKey)
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "deepseek-web" || kind == "ds-web" {
		userToken := strings.TrimSpace(req.APIKey)
		var parsed struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(userToken), &parsed); err == nil && parsed.Value != "" {
			userToken = parsed.Value
		}
		if userToken == "" {
			c.JSON(http.StatusOK, gin.H{"ok": false, "error": "userToken is required"})
			return
		}
		probeURL := "https://chat.deepseek.com/api/v0/users/current"
		httpReq, errReq := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, probeURL, nil)
		if errReq != nil {
			c.JSON(http.StatusOK, gin.H{"ok": false, "error": errReq.Error()})
			return
		}
		httpReq.Header.Set("Authorization", "Bearer "+userToken)
		httpReq.Header.Set("Accept", "*/*")
		httpReq.Header.Set("Origin", "https://chat.deepseek.com")
		httpReq.Header.Set("Referer", "https://chat.deepseek.com/")
		httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
		httpReq.Header.Set("X-Client-Bundle-Id", "com.deepseek.chat")
		httpReq.Header.Set("X-Client-Platform", "web")
		httpReq.Header.Set("X-Client-Version", "2.0.0")

		client := &http.Client{Timeout: 10 * time.Second}
		resp, errDo := client.Do(httpReq)
		if errDo != nil {
			c.JSON(http.StatusOK, gin.H{"ok": false, "error": "Could not reach chat.deepseek.com"})
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			c.JSON(http.StatusOK, gin.H{"ok": false, "status": resp.StatusCode, "error": "userToken is invalid or expired (HTTP 401/403)"})
			return
		}
		var res struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				BizData struct {
					Token string `json:"token"`
					Email string `json:"email"`
				} `json:"biz_data"`
			} `json:"data"`
			BizData struct {
				Token string `json:"token"`
				Email string `json:"email"`
			} `json:"biz_data"`
		}
		_ = json.Unmarshal(body, &res)
		if res.Code != 0 {
			c.JSON(http.StatusOK, gin.H{"ok": false, "error": fmt.Sprintf("DeepSeek rejected token: %s (code %d)", res.Msg, res.Code)})
			return
		}
		token := res.Data.BizData.Token
		email := res.Data.BizData.Email
		if token == "" {
			token = res.BizData.Token
			email = res.BizData.Email
		}
		if token == "" {
			c.JSON(http.StatusOK, gin.H{"ok": false, "error": "DeepSeek returned empty access token"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":           true,
			"status":       http.StatusOK,
			"model_count":  14,
			"models_count": 14,
			"email":        email,
		})
		return
	}

	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "base_url must start with http:// or https://"})
		return
	}
	if apiKey == "" {
		if strings.Contains(strings.ToLower(baseURL), "opencode.ai") {
			apiKey = "public"
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "api_key is required"})
			return
		}
	}

	listURL := baseURL + "/models"
	headers := map[string]string{
		"Accept": "application/json",
	}
	switch kind {
	case "anthropic":
		if !strings.HasSuffix(baseURL, "/v1") {
			listURL = baseURL + "/v1/models"
		}
		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
	case "gemini":
		if strings.Contains(baseURL, "googleapis.com") || baseURL == "" {
			baseURL = "https://generativelanguage.googleapis.com"
		}
		listURL = baseURL + "/v1beta/models?key=" + url.QueryEscape(apiKey)
	case "cloudflare", "cloudflare-ai":
		listURL = strings.Replace(baseURL, "/ai/v1", "/ai/models/search", 1)
		headers["Authorization"] = "Bearer " + apiKey
	default: // "openai-compat"
		if strings.Contains(baseURL, "api.cloudflare.com") {
			listURL = strings.Replace(baseURL, "/ai/v1", "/ai/models/search", 1)
		}
		headers["Authorization"] = "Bearer " + apiKey
	}

	httpReq, errReq := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, listURL, nil)
	if errReq != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "error": fmt.Sprintf("Invalid base URL: %v", errReq)})
		return
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "error": "Could not reach the provider host — check the Base URL."})
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		c.JSON(http.StatusOK, gin.H{
			"ok":     false,
			"status": resp.StatusCode,
			"error":  humanizeProbeStatus(resp.StatusCode),
		})
		return
	}

	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "error": "Reached the provider but could not read its response."})
		return
	}

	modelCount := len(parseDiscoveredModelIDs(body))
	c.JSON(http.StatusOK, gin.H{
		"ok":           true,
		"status":       http.StatusOK,
		"model_count":  modelCount,
		"models_count": modelCount,
	})
}

func humanizeProbeStatus(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "The API key was rejected (401). Double-check it."
	case http.StatusForbidden:
		return "This key is valid but not allowed to list models (403)."
	case http.StatusNotFound:
		return "No model listing found at that Base URL (404) — check the path."
	case http.StatusTooManyRequests:
		return "The provider rate-limited the check (429) — try again shortly."
	default:
		return fmt.Sprintf("The provider answered with HTTP %d instead of a model listing.", status)
	}
}
