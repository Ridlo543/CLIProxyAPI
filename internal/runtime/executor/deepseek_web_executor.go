package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

var (
	_ cliproxyauth.ProviderExecutor = (*DeepSeekWebExecutor)(nil)
)

const (
	deepSeekWebBaseURL = "https://chat.deepseek.com"
	deepSeekAPIBaseURL = "https://chat.deepseek.com/api"
	deepSeekCompletion = "https://chat.deepseek.com/api/v0/chat/completion"
)

var deepSeekFakeHeaders = map[string]string{
	"Accept":             "*/*",
	"Accept-Language":   "en-US,en;q=0.9",
	"Origin":            deepSeekWebBaseURL,
	"Referer":           deepSeekWebBaseURL + "/",
	"User-Agent":        "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36",
	"X-Client-Bundle-Id": "com.deepseek.chat",
	"X-Client-Locale":    "en-US",
	"X-Client-Platform":  "web",
	"X-Client-Version":   "2.0.0",
}

type deepSeekTokenCacheEntry struct {
	accessToken string
	expiresAt   time.Time
	email       string
}

type DeepSeekWebExecutor struct {
	cfg        *config.Config
	tokenMu    sync.RWMutex
	tokenCache map[string]deepSeekTokenCacheEntry
}

func NewDeepSeekWebExecutor(cfg *config.Config) *DeepSeekWebExecutor {
	return &DeepSeekWebExecutor{
		cfg:        cfg,
		tokenCache: make(map[string]deepSeekTokenCacheEntry),
	}
}

func (e *DeepSeekWebExecutor) Identifier() string {
	return "deepseek-web"
}

func (e *DeepSeekWebExecutor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatOpenAI
}

func extractDeepSeekUserToken(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	candidates := []string{}
	if auth.Attributes != nil {
		candidates = append(candidates, auth.Attributes["user_token"], auth.Attributes["api_key"], auth.Attributes["access_token"])
	}
	if auth.Metadata != nil {
		for _, k := range []string{"user_token", "api_key", "access_token"} {
			if v, ok := auth.Metadata[k].(string); ok {
				candidates = append(candidates, v)
			}
		}
	}
	for _, raw := range candidates {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		var parsed struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(t), &parsed); err == nil && parsed.Value != "" {
			return parsed.Value
		}
		return t
	}
	return ""
}

func (e *DeepSeekWebExecutor) getCachedAccessToken(userToken string) (string, bool) {
	e.tokenMu.RLock()
	defer e.tokenMu.RUnlock()
	entry, ok := e.tokenCache[userToken]
	if !ok || time.Now().After(entry.expiresAt) {
		return "", false
	}
	return entry.accessToken, true
}

func (e *DeepSeekWebExecutor) setCachedAccessToken(userToken, accessToken, email string) {
	e.tokenMu.Lock()
	defer e.tokenMu.Unlock()
	e.tokenCache[userToken] = deepSeekTokenCacheEntry{
		accessToken: accessToken,
		expiresAt:   time.Now().Add(50 * time.Minute),
		email:       email,
	}
}
func (e *DeepSeekWebExecutor) invalidateCachedAccessToken(userToken string) {
	e.tokenMu.Lock()
	defer e.tokenMu.Unlock()
	delete(e.tokenCache, userToken)
}


func (e *DeepSeekWebExecutor) acquireAccessToken(ctx context.Context, auth *cliproxyauth.Auth, userToken string) (string, string, error) {
	if cached, ok := e.getCachedAccessToken(userToken); ok {
		e.tokenMu.RLock()
		email := e.tokenCache[userToken].email
		e.tokenMu.RUnlock()
		return cached, email, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, deepSeekAPIBaseURL+"/v0/users/current", nil)
	if err != nil {
		return "", "", err
	}
	for k, v := range deepSeekFakeHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+userToken)

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 15*time.Second)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("deepseek-web users/current request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("read users/current response failed: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", "", fmt.Errorf("userToken is invalid or expired (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("deepseek-web users/current HTTP %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var jsonResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			BizMsg  string `json:"biz_msg"`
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
	if err := json.Unmarshal(bodyBytes, &jsonResp); err != nil {
		return "", "", fmt.Errorf("decode users/current response failed: %w", err)
	}
	if jsonResp.Code != 0 {
		e.invalidateCachedAccessToken(userToken)
		msg := jsonResp.Msg
		if msg == "" {
			msg = jsonResp.Data.BizMsg
		}
		if jsonResp.Code == 40003 {
			return "", "", statusErr{code: http.StatusUnauthorized, msg: "DeepSeek userToken is invalid or expired — please update your userToken in Management"}
		}
		return "", "", fmt.Errorf("deepseek rejected userToken: %s (code %d)", msg, jsonResp.Code)
	}

	token := jsonResp.Data.BizData.Token
	email := jsonResp.Data.BizData.Email
	if token == "" {
		token = jsonResp.BizData.Token
		email = jsonResp.BizData.Email
	}
	if token == "" {
		return "", "", errors.New("no access token in deepseek users/current response")
	}

	e.setCachedAccessToken(userToken, token, email)
	return token, email, nil
}

func generateFakeDeepSeekCookie() string {
	ts := time.Now().UnixMilli()
	var b [9]byte
	_, _ = rand.Read(b[:])
	hexID := hex.EncodeToString(b[:])
	uid := uuid.New().String()
	return fmt.Sprintf("intercom-HWWAFSESTIME=%d; HWWAFSESID=%s; Hm_lvt_%s=%d; _frid=%s", ts, hexID, uid, ts/1000, uid)
}

func (e *DeepSeekWebExecutor) createSession(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deepSeekAPIBaseURL+"/v0/chat_session/create", bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", err
	}
	for k, v := range deepSeekFakeHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Cookie", generateFakeDeepSeekCookie())

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 15*time.Second)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("create session request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read create session response failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("create session HTTP %d: %s", resp.StatusCode, string(bodyBytes))
	}
	var jsonResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			BizMsg  string `json:"biz_msg"`
			BizData struct {
				ChatSession struct {
					ID string `json:"id"`
				} `json:"chat_session"`
			} `json:"biz_data"`
		} `json:"data"`
		BizData struct {
			ChatSession struct {
				ID string `json:"id"`
			} `json:"chat_session"`
		} `json:"biz_data"`
	}
	if err := json.Unmarshal(bodyBytes, &jsonResp); err != nil {
		return "", fmt.Errorf("decode create session failed: %w", err)
	}
	if jsonResp.Code != 0 {
		msg := jsonResp.Msg
		if msg == "" {
			msg = jsonResp.Data.BizMsg
		}
		return "", fmt.Errorf("deepseek session creation error (code %d: %s)", jsonResp.Code, msg)
	}
	id := jsonResp.Data.BizData.ChatSession.ID
	if id == "" {
		id = jsonResp.BizData.ChatSession.ID
	}
	if id == "" {
		return "", errors.New("no chat session id returned from deepseek")
	}
	return id, nil
}

func (e *DeepSeekWebExecutor) deleteSession(ctx context.Context, auth *cliproxyauth.Auth, accessToken, sessionID string) {
	if sessionID == "" {
		return
	}
	payload, _ := json.Marshal(map[string]string{"chat_session_id": sessionID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deepSeekAPIBaseURL+"/v0/chat_session/delete", bytes.NewReader(payload))
	if err != nil {
		return
	}
	for k, v := range deepSeekFakeHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 10*time.Second)
	if resp, err := httpClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

func (e *DeepSeekWebExecutor) getPowChallenge(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) (deepSeekPowChallenge, error) {
	var ch deepSeekPowChallenge
	payload := []byte(`{"target_path":"/api/v0/chat/completion"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deepSeekAPIBaseURL+"/v0/chat/create_pow_challenge", bytes.NewReader(payload))
	if err != nil {
		return ch, err
	}
	for k, v := range deepSeekFakeHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 15*time.Second)
	resp, err := httpClient.Do(req)
	if err != nil {
		return ch, fmt.Errorf("request create_pow_challenge failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return ch, fmt.Errorf("read create_pow_challenge response failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ch, fmt.Errorf("create_pow_challenge HTTP %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var jsonResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			BizMsg  string `json:"biz_msg"`
			BizData struct {
				Challenge deepSeekPowChallenge `json:"challenge"`
			} `json:"biz_data"`
		} `json:"data"`
		BizData struct {
			Challenge deepSeekPowChallenge `json:"challenge"`
		} `json:"biz_data"`
	}
	if err := json.Unmarshal(bodyBytes, &jsonResp); err != nil {
		return ch, fmt.Errorf("decode create_pow_challenge failed: %w", err)
	}
	if jsonResp.Code != 0 {
		msg := jsonResp.Msg
		if msg == "" {
			msg = jsonResp.Data.BizMsg
		}
		return ch, fmt.Errorf("deepseek create_pow_challenge error (code %d: %s)", jsonResp.Code, msg)
	}
	candidate := jsonResp.Data.BizData.Challenge
	if candidate.Challenge == "" {
		candidate = jsonResp.BizData.Challenge
	}
	if candidate.Challenge == "" {
		return ch, errors.New("no challenge in create_pow_challenge response")
	}
	candidate.TargetPath = "/api/v0/chat/completion"
	return candidate, nil
}

func (e *DeepSeekWebExecutor) PrepareRequest(req *http.Request, _ *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	for k, v := range deepSeekFakeHeaders {
		req.Header.Set(k, v)
	}
	return nil
}

func (e *DeepSeekWebExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("deepseek-web executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

func (e *DeepSeekWebExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, errors.New("deepseek-web executor: auth is nil")
	}
	userToken := extractDeepSeekUserToken(auth)
	if userToken == "" {
		return nil, errors.New("deepseek-web executor: missing userToken")
	}
	accessToken, email, err := e.acquireAccessToken(ctx, auth, userToken)
	if err != nil {
		return nil, err
	}
	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["access_token"] = accessToken
	if email != "" {
		updated.Metadata["email"] = email
		updated.Label = email
	}
	updated.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	if updated.Attributes == nil {
		updated.Attributes = make(map[string]string)
	}
	updated.Attributes["access_token"] = accessToken
	if email != "" {
		updated.Attributes["email"] = email
	}
	updated.LastRefreshedAt = time.Now()
	return updated, nil
}

func (e *DeepSeekWebExecutor) CountTokens(_ context.Context, _ *cliproxyauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	tokens := int64(len(req.Payload) / 4)
	out := []byte(fmt.Sprintf(`{"total_tokens":%d,"input_tokens":%d}`, tokens, tokens))
	return cliproxyexecutor.Response{Payload: out}, nil
}

func resolveDeepSeekModelOptions(model string, reqPayload map[string]any) (modelType string, thinkingEnabled bool, searchEnabled bool) {
	m := strings.ToLower(model)
	modelType = "default"
	if strings.Contains(m, "pro") || strings.Contains(m, "expert") {
		modelType = "expert"
	}
	thinkingEnabled = strings.Contains(m, "r1") || strings.Contains(m, "think") || strings.Contains(m, "reason")
	if !thinkingEnabled {
		if th, ok := reqPayload["thinking_enabled"].(bool); ok && th {
			thinkingEnabled = true
		} else if th, ok := reqPayload["thinking"].(bool); ok && th {
			thinkingEnabled = true
		}
	}
	searchEnabled = strings.Contains(m, "search")
	if !searchEnabled {
		if se, ok := reqPayload["search_enabled"].(bool); ok && se {
			searchEnabled = true
		} else if se, ok := reqPayload["web_search"].(bool); ok && se {
			searchEnabled = true
		}
	}
	return modelType, thinkingEnabled, searchEnabled
}

type deepSeekSSEFragment struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

type deepSeekSSEPayload struct {
	P string `json:"p"`
	O string `json:"o"`
	V any    `json:"v"`
}

func (e *DeepSeekWebExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	userToken := extractDeepSeekUserToken(auth)
	if userToken == "" {
		return resp, statusErr{code: http.StatusBadRequest, msg: "missing userToken: paste it from chat.deepseek.com localStorage"}
	}

	accessToken, _, err := e.acquireAccessToken(ctx, auth, userToken)
	if err != nil {
		return resp, statusErr{code: http.StatusUnauthorized, msg: err.Error()}
	}

	var reqPayload map[string]any
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &reqPayload)
	}

	rawTools, _ := reqPayload["tools"].([]any)
	hasTools := len(rawTools) > 0
	nonce := ""
	toolPrompt := ""
	if hasTools {
		nonce = generateDeepSeekNonce()
		toolPrompt = serializeDeepSeekToolPrompt(rawTools, nonce)
	}

	rawMessages, _ := reqPayload["messages"].([]any)
	var prompt string
	if hasTools {
		prompt = buildDeepSeekToolConversationPrompt(rawMessages, toolPrompt)
	} else {
		prompt = messagesToDeepSeekPrompt(rawMessages, 0)
	}

	modelType, thinkingEnabled, searchEnabled := resolveDeepSeekModelOptions(baseModel, reqPayload)

	sessionID, err := e.createSession(ctx, auth, accessToken)
	if err != nil {
		e.invalidateCachedAccessToken(userToken)
		var errRetry error
		accessToken, _, errRetry = e.acquireAccessToken(ctx, auth, userToken)
		if errRetry == nil {
			sessionID, err = e.createSession(ctx, auth, accessToken)
		}
		if err != nil {
			return resp, statusErr{code: http.StatusUnauthorized, msg: fmt.Sprintf("failed to create deepseek session: %v", err)}
		}
	}
	defer e.deleteSession(context.Background(), auth, accessToken, sessionID)

	powChallenge, err := e.getPowChallenge(ctx, auth, accessToken)
	if err != nil {
		e.invalidateCachedAccessToken(userToken)
		var errRetry error
		accessToken, _, errRetry = e.acquireAccessToken(ctx, auth, userToken)
		if errRetry == nil {
			powChallenge, err = e.getPowChallenge(ctx, auth, accessToken)
		}
		if err != nil {
			return resp, statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("failed to get PoW challenge: %v", err)}
		}
	}
	powAnswer, err := SolveDeepSeekPow(ctx, powChallenge)
	if err != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("failed to solve PoW: %v", err)}
	}

	completionBody := map[string]any{
		"chat_session_id":   sessionID,
		"parent_message_id": nil,
		"model_type":        modelType,
		"prompt":            prompt,
		"ref_file_ids":      []string{},
		"thinking_enabled":  thinkingEnabled,
		"search_enabled":    searchEnabled,
		"preempt":           false,
	}
	payloadBytes, err := json.Marshal(completionBody)
	if err != nil {
		return resp, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, deepSeekCompletion, bytes.NewReader(payloadBytes))
	if err != nil {
		return resp, err
	}
	for k, v := range deepSeekFakeHeaders {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("X-Ds-Pow-Response", powAnswer)
	httpReq.Header.Set("X-Client-Timezone-Offset", "0")
	httpReq.Header.Set("Cookie", generateFakeDeepSeekCookie())

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		return resp, err
	}
	defer func() { _ = httpResp.Body.Close() }()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, _ := io.ReadAll(httpResp.Body)
		return resp, statusErr{code: httpResp.StatusCode, msg: fmt.Sprintf("deepseek API error (%d): %s", httpResp.StatusCode, string(body))}
	}

	var contentBuilder strings.Builder
	var reasoningBuilder strings.Builder
	currentPath := "content"
	if thinkingEnabled {
		currentPath = "thinking"
	}

	scanner := bufio.NewScanner(httpResp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") && !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), "data:"))
		if dataStr == "[DONE]" {
			break
		}
		frags := parseDeepSeekSSEData(dataStr, thinkingEnabled, &currentPath)
		for _, fr := range frags {
			if fr.Path == "thinking" {
				reasoningBuilder.WriteString(fr.Text)
			} else {
				contentBuilder.WriteString(fr.Text)
			}
		}
	}

	finalContent := contentBuilder.String()
	finalReasoning := reasoningBuilder.String()

	var toolCalls []deepSeekParsedToolCall
	finishReason := "stop"
	if hasTools {
		finalContent, toolCalls = parseDeepSeekToolCalls(finalContent, fmt.Sprintf("call-%d", time.Now().UnixNano()), rawTools, nonce)
		if len(toolCalls) > 0 {
			finishReason = "tool_calls"
		}
	}

	created := time.Now().Unix()
	respID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	msgOut := map[string]any{
		"role":    "assistant",
		"content": finalContent,
	}
	if finalReasoning != "" {
		msgOut["reasoning_content"] = finalReasoning
	}
	if len(toolCalls) > 0 {
		var tcList []map[string]any
		for _, tc := range toolCalls {
			tcList = append(tcList, map[string]any{
				"id":   tc.ID,
				"type": "function",
				"function": map[string]any{
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				},
			})
		}
		msgOut["tool_calls"] = tcList
		if finalContent == "" {
			msgOut["content"] = nil
		}
	}

	openaiResp := map[string]any{
		"id":      respID,
		"object":  "chat.completion",
		"created": created,
		"model":   baseModel,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       msgOut,
				"finish_reason": finishReason,
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     len(prompt) / 4,
			"completion_tokens": (len(finalContent) + len(finalReasoning)) / 4,
			"total_tokens":      (len(prompt) + len(finalContent) + len(finalReasoning)) / 4,
		},
	}
	outBytes, err := json.Marshal(openaiResp)
	if err != nil {
		return resp, err
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(outBytes))
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	return cliproxyexecutor.Response{
		Payload: outBytes,
		Headers: hdr,
	}, nil
}

func (e *DeepSeekWebExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)

	userToken := extractDeepSeekUserToken(auth)
	if userToken == "" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "missing userToken: paste it from chat.deepseek.com localStorage"}
	}

	accessToken, _, err := e.acquireAccessToken(ctx, auth, userToken)
	if err != nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: err.Error()}
	}

	var reqPayload map[string]any
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &reqPayload)
	}

	rawTools, _ := reqPayload["tools"].([]any)
	hasTools := len(rawTools) > 0
	if hasTools {
		// When tools are requested, we execute non-stream to parse tool envelopes safely,
		// and synthesize stream chunks for the client.
		nonStreamResp, errExec := e.Execute(ctx, auth, req, opts)
		if errExec != nil {
			return nil, errExec
		}
		chunks := synthesizeDeepSeekToolStreamChunks(nonStreamResp.Payload, baseModel)
		out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
		for _, c := range chunks {
			out <- cliproxyexecutor.StreamChunk{Payload: c}
		}
		close(out)
		hdr := nonStreamResp.Headers.Clone()
		if hdr == nil {
			hdr = make(http.Header)
		}
		hdr.Set("Content-Type", "text/event-stream")
		return &cliproxyexecutor.StreamResult{Headers: hdr, Chunks: out}, nil
	}

	rawMessages, _ := reqPayload["messages"].([]any)
	prompt := messagesToDeepSeekPrompt(rawMessages, 0)
	modelType, thinkingEnabled, searchEnabled := resolveDeepSeekModelOptions(baseModel, reqPayload)

	sessionID, err := e.createSession(ctx, auth, accessToken)
	if err != nil {
		e.invalidateCachedAccessToken(userToken)
		var errRetry error
		accessToken, _, errRetry = e.acquireAccessToken(ctx, auth, userToken)
		if errRetry == nil {
			sessionID, err = e.createSession(ctx, auth, accessToken)
		}
		if err != nil {
			return nil, statusErr{code: http.StatusUnauthorized, msg: fmt.Sprintf("failed to create deepseek session: %v", err)}
		}
	}

	powChallenge, err := e.getPowChallenge(ctx, auth, accessToken)
	if err != nil {
		e.deleteSession(context.Background(), auth, accessToken, sessionID)
		e.invalidateCachedAccessToken(userToken)
		var errRetry error
		accessToken, _, errRetry = e.acquireAccessToken(ctx, auth, userToken)
		if errRetry == nil {
			powChallenge, err = e.getPowChallenge(ctx, auth, accessToken)
		}
		if err != nil {
			return nil, statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("failed to get PoW challenge: %v", err)}
		}
	}
	powAnswer, err := SolveDeepSeekPow(ctx, powChallenge)
	if err != nil {
		e.deleteSession(context.Background(), auth, accessToken, sessionID)
		return nil, statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("failed to solve PoW: %v", err)}
	}

	completionBody := map[string]any{
		"chat_session_id":   sessionID,
		"parent_message_id": nil,
		"model_type":        modelType,
		"prompt":            prompt,
		"ref_file_ids":      []string{},
		"thinking_enabled":  thinkingEnabled,
		"search_enabled":    searchEnabled,
		"preempt":           false,
	}
	payloadBytes, err := json.Marshal(completionBody)
	if err != nil {
		e.deleteSession(context.Background(), auth, accessToken, sessionID)
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, deepSeekCompletion, bytes.NewReader(payloadBytes))
	if err != nil {
		e.deleteSession(context.Background(), auth, accessToken, sessionID)
		return nil, err
	}
	for k, v := range deepSeekFakeHeaders {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("X-Ds-Pow-Response", powAnswer)
	httpReq.Header.Set("X-Client-Timezone-Offset", "0")
	httpReq.Header.Set("Cookie", generateFakeDeepSeekCookie())

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		e.deleteSession(context.Background(), auth, accessToken, sessionID)
		return nil, err
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, _ := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		e.deleteSession(context.Background(), auth, accessToken, sessionID)
		return nil, statusErr{code: httpResp.StatusCode, msg: fmt.Sprintf("deepseek API error (%d): %s", httpResp.StatusCode, string(body))}
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			_ = httpResp.Body.Close()
			e.deleteSession(context.Background(), auth, accessToken, sessionID)
		}()

		respID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
		created := time.Now().Unix()

		// Emit initial assistant role chunk
		initChunk := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`, respID, created, baseModel)
		select {
		case out <- cliproxyexecutor.StreamChunk{Payload: []byte(initChunk)}:
		case <-ctx.Done():
			return
		}
		currentPath := "content"
		if thinkingEnabled {
			currentPath = "thinking"
		}
		scanner := bufio.NewScanner(httpResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") && !strings.HasPrefix(line, "data:") {
				continue
			}
			dataStr := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), "data:"))
			if dataStr == "[DONE]" {
				break
			}
			var msg deepSeekSSEPayload
			if err := json.Unmarshal([]byte(dataStr), &msg); err != nil {
				continue
			}
			frags := parseDeepSeekSSEData(dataStr, thinkingEnabled, &currentPath)
			for _, fr := range frags {
				if fr.Text == "" {
					continue
				}
				var deltaJSON []byte
				if fr.Path == "thinking" {
					deltaJSON, _ = json.Marshal(map[string]string{"reasoning_content": fr.Text})
				} else {
					deltaJSON, _ = json.Marshal(map[string]string{"content": fr.Text})
				}
				chunk := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":%s,"finish_reason":null}]}`, respID, created, baseModel, string(deltaJSON))
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: []byte(chunk)}:
				case <-ctx.Done():
					return
				}
			}
		}

		// Emit final stop chunk & [DONE]
		stopChunk := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, respID, created, baseModel)
		select {
		case out <- cliproxyexecutor.StreamChunk{Payload: []byte(stopChunk)}:
		case <-ctx.Done():
			return
		}
	}()

	headers := httpResp.Header.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{
		Headers: headers,
		Chunks:  out,
	}, nil
}

func synthesizeDeepSeekToolStreamChunks(nonStreamPayload []byte, model string) [][]byte {
	var resp struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Choices []struct {
			Message struct {
				Role             string  `json:"role"`
				Content          *string `json:"content"`
				ReasoningContent string  `json:"reasoning_content"`
				ToolCalls        []any   `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(nonStreamPayload, &resp); err != nil || len(resp.Choices) == 0 {
		return [][]byte{nonStreamPayload}
	}
	id := resp.ID
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	created := resp.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	msg := resp.Choices[0].Message
	finishReason := resp.Choices[0].FinishReason
	if finishReason == "" {
		finishReason = "stop"
	}

	var chunks [][]byte
	c1 := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`, id, created, model)
	chunks = append(chunks, []byte(c1))

	if msg.ReasoningContent != "" {
		delta, _ := json.Marshal(map[string]string{"reasoning_content": msg.ReasoningContent})
		c := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":%s,"finish_reason":null}]}`, id, created, model, string(delta))
		chunks = append(chunks, []byte(c))
	}

	if msg.Content != nil && *msg.Content != "" {
		delta, _ := json.Marshal(map[string]string{"content": *msg.Content})
		c := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":%s,"finish_reason":null}]}`, id, created, model, string(delta))
		chunks = append(chunks, []byte(c))
	}

	if len(msg.ToolCalls) > 0 {
		delta, _ := json.Marshal(map[string]any{"tool_calls": msg.ToolCalls})
		c := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":%s,"finish_reason":null}]}`, id, created, model, string(delta))
		chunks = append(chunks, []byte(c))
	}

	cStop := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, id, created, model, finishReason)
	chunks = append(chunks, []byte(cStop))
	return chunks
}

type deepSeekParsedFragment struct {
	Path string // "thinking" or "content"
	Text string
}

func parseDeepSeekSSEData(dataStr string, thinkingModel bool, currentPath *string) []deepSeekParsedFragment {
	var data map[string]any
	if err := json.Unmarshal([]byte(dataStr), &data); err != nil {
		return nil
	}

	var out []deepSeekParsedFragment
	emitFrag := func(fragType, content string) {
		if content == "" {
			return
		}
		path := *currentPath
		switch strings.ToUpper(strings.TrimSpace(fragType)) {
		case "THINK":
			path = "thinking"
			*currentPath = "thinking"
		case "ANSWER", "RESPONSE":
			path = "content"
			*currentPath = "content"
		default:
			if path == "" {
				if thinkingModel {
					path = "thinking"
				} else {
					path = "content"
				}
			}
		}
		out = append(out, deepSeekParsedFragment{Path: path, Text: content})
	}

	v := data["v"]
	p, _ := data["p"].(string)

	// 1. v is an object with response
	if vMap, ok := v.(map[string]any); ok {
		if respMap, ok := vMap["response"].(map[string]any); ok {
			if th, ok := respMap["thinking_enabled"].(bool); ok {
				if th {
					*currentPath = "thinking"
				} else {
					*currentPath = "content"
				}
			}
			if fragments, ok := respMap["fragments"].([]any); ok {
				for _, item := range fragments {
					if fm, ok := item.(map[string]any); ok {
						ft, _ := fm["type"].(string)
						fc, _ := fm["content"].(string)
						emitFrag(ft, fc)
					}
				}
			}
		}
		if ft, ok := vMap["type"].(string); ok {
			fc, _ := vMap["content"].(string)
			emitFrag(ft, fc)
		}
	}

	// 2. p == "response/fragments"
	if p == "response/fragments" {
		if slice, ok := v.([]any); ok {
			for _, item := range slice {
				if fm, ok := item.(map[string]any); ok {
					ft, _ := fm["type"].(string)
					fc, _ := fm["content"].(string)
					emitFrag(ft, fc)
				}
			}
		}
	}

	// 3. v is a direct string
	if str, ok := v.(string); ok && str != "" && str != "FINISHED" {
		path := *currentPath
		if path == "" {
			if thinkingModel {
				path = "thinking"
			} else {
				path = "content"
			}
		}
		out = append(out, deepSeekParsedFragment{Path: path, Text: str})
	}

	// 4. p == "response" and v is an array of updates
	if p == "response" {
		if slice, ok := v.([]any); ok {
			for _, item := range slice {
				if entry, ok := item.(map[string]any); ok {
					if entry["p"] == "response" {
						if ev, ok := entry["v"].(map[string]any); ok {
							if th, ok := ev["thinking_enabled"].(bool); ok {
								if th {
									*currentPath = "thinking"
								} else {
									*currentPath = "content"
								}
							}
						}
					}
					if evSlice, ok := entry["v"].([]any); ok {
						for _, sub := range evSlice {
							if subMap, ok := sub.(map[string]any); ok {
								c, _ := subMap["content"].(string)
								t, _ := subMap["type"].(string)
								emitFrag(t, c)
							}
						}
					}
				}
			}
		}
	}

	return out
}
