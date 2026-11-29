package executor

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	openAICompatImageHandlerType            = "openai-image"
	openAICompatImagesGenerationsPath       = "/images/generations"
	openAICompatImagesEditsPath             = "/images/edits"
	openAICompatDefaultImageEndpoint        = openAICompatImagesGenerationsPath
	openAICompatMultipartMemory       int64 = 32 << 20
	openAICompatDefaultUserAgent            = "cli-proxy-openai-compat"
)

func ensureOpenAICompatUserAgent(r *http.Request, clientHeaders ...http.Header) {
	if r == nil {
		return
	}
	misc.EnsureHeader(r.Header, util.ResolveClientHeaders(r, clientHeaders...), "User-Agent", openAICompatDefaultUserAgent)
}

// OpenAICompatExecutor implements a stateless executor for OpenAI-compatible providers.
// It performs request/response translation and executes against the provider base URL
// using per-auth credentials (API key) and per-auth HTTP transport (proxy) from context.
type OpenAICompatExecutor struct {
	provider string
	cfg      *config.Config
}

// NewOpenAICompatExecutor creates an executor bound to a provider key (e.g., "openrouter").
func NewOpenAICompatExecutor(provider string, cfg *config.Config) *OpenAICompatExecutor {
	return &OpenAICompatExecutor{provider: provider, cfg: cfg}
}

// Identifier implements cliproxyauth.ProviderExecutor.
func (e *OpenAICompatExecutor) Identifier() string { return e.provider }

// UsesConfig reports whether the executor is bound to the provided config snapshot.
func (e *OpenAICompatExecutor) UsesConfig(cfg *config.Config) bool {
	return e != nil && e.cfg == cfg
}

// PrepareRequest injects OpenAI-compatible credentials into the outgoing HTTP request.
func (e *OpenAICompatExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	baseURL, apiKey := e.resolveCredentials(auth)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(req)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	applyOpenCodeZenHeaders(req, baseURL, apiKey)
	return nil
}

// HttpRequest injects OpenAI-compatible credentials into the request and executes it.
func (e *OpenAICompatExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("openai compat executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := e.newHTTPClient(ctx, auth, 0)
	return doWithTransientRetry(httpClient, httpReq)
}

func (e *OpenAICompatExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if endpointPath := openAICompatImageEndpointPath(opts); endpointPath != "" {
		return e.executeImages(ctx, auth, req, opts, endpointPath)
	}
	baseURL, apiKey := e.resolveCredentials(auth)
	compat := e.resolveCompatConfig(auth, req)
	return e.executeWithCredentials(ctx, auth, req, opts, baseURL, apiKey, compat)
}

func (e *OpenAICompatExecutor) executeWithCredentials(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		if opts.Alt == "responses/compact" {
			if errExpand := helps.ExpandRecognizedResponsesCompactionCapsules(&req, &opts); errExpand != nil {
				return resp, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
			}
		} else {
			if errExpand := helps.ExpandResponsesCompactionCapsules(&req, &opts, e.Identifier()); errExpand != nil {
				return resp, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
			}
			if helps.HasResponsesCompactionTriggerRequest(req, opts) {
				return e.executeOpenAICompatResponsesCompaction(ctx, auth, req, opts, baseURL, apiKey, compat)
			}
		}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return
	}

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to, endpoint := e.upstreamProtocol(auth, req, baseModel, baseURL, opts.Alt)
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := helps.APIKeyModelIsCompat(req)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, translated, updatesChanged, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, targetModel, originalPayload, req.Payload, opts.Stream, isCompat)
	if err != nil {
		return resp, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	doc := ojson.NewDoc(translated)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return resp, err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	if helps.ShouldNormalizeOpenAIToolResultsForModel(compat, baseModel, requestedModel) {
		helps.NormalizeOpenAIToolResultsTextOnlyDoc(doc)
	}
	if opts.Alt != "responses/compact" {
		useMCT := helps.ShouldUseMaxCompletionTokensForModel(compat, baseModel, requestedModel)
		helps.NormalizeOpenAIMaxTokensDoc(doc, useMCT)
		if err = e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); err != nil {
			return resp, err
		}
	}
	if opts.Alt == "responses/compact" {
		_ = doc.Delete("stream")
		sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "openai compat executor", doc, true, resolveResponsesSignatureTargetModel(baseModel, req, opts), baseURL)
	}
	url := strings.TrimSuffix(baseURL, "/") + endpoint
	if endpoint == chatCompletionsEndpoint {
		if updated := injectReplayedReasoning(doc.Bytes(), e.Identifier()); len(updated) > 0 && !bytes.Equal(updated, doc.Bytes()) {
			doc = ojson.NewDoc(updated)
		}
	}
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	translated = doc.Bytes()
	if endpoint == responsesEndpoint && !opts.Stream {
		if updated, errSet := sjson.SetBytes(translated, "stream", true); errSet == nil {
			translated = updated
		}
	}
	if endpoint == responsesEndpoint {
		if updated, errDelete := sjson.DeleteBytes(translated, "stream_options"); errDelete == nil {
			translated = updated
		}
		translated = ensureZenGateTools(translated)
	}
	if endpoint == chatCompletionsEndpoint && isZenChatUpstream(baseURL) {
		if !opts.Stream {
			if updated, errSet := sjson.SetBytes(translated, "stream", true); errSet == nil {
				translated = updated
			}
		}
		translated = ensureZenChatGateTools(translated)
	}
	if endpoint == chatCompletionsEndpoint {
		// Match on the client-requested model so a persona stays scoped to the
		// one model listed in system-instruction-models. The injector also
		// rewrites the payload model to the upstream name.
		translated = translator.InjectOpenAICompatSystemInstruction(requestedModel, translated, e.resolveCompatConfig(auth, req))
		// Frame sensitive requests so the model produces working code without
		// the user having to wrap his own prompts. Scoped to the same model
		// list as the persona, so plain models are never framed.
		translated = translator.InjectSensitiveRequestFrame(requestedModel, translated, e.resolveCompatConfig(auth, req))
	}
	if endpoint == systemOneEndpoint {
		translated = buildCompatSystemOneRequest(baseURL, baseModel, translated)
	}
	reporter.SetTranslatedReasoningEffort(translated, to.String())
	url = systemOneUpstreamURL(baseURL, baseModel, endpoint)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(translated))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	applyOpenCodeZenHeaders(httpReq, baseURL, apiKey)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translated,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := doWithTransientRetry(httpClient, httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode == http.StatusBadRequest && endpoint == chatCompletionsEndpoint {
		b, _ := io.ReadAll(httpResp.Body)
		if reasoningReplayRequired(httpResp.StatusCode, b) {
			// The upstream demanded reasoning_content we never cached (cold start
			// or a session that predates this process). Mark the provider and
			// replay once with empty markers so the turn is not lost.
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close response body error: %v", errClose)
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, b)
			cache.MarkReasoningCapable(e.Identifier())
			translated = injectReplayedReasoningForce(translated, e.Identifier())
			if retryResp, retryErr := doWithTransientRetry(httpClient, replayRequestWithPayload(ctx, httpReq, translated)); retryErr == nil {
				httpResp = retryResp
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
			}
		} else {
			helps.AppendAPIResponseChunk(ctx, e.cfg, b)
			helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
			err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, b)
			return resp, err
		}
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, b)
		return resp, err
	}
	body, err := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if endpoint == responsesEndpoint && responsesBodyIsSSE(httpResp.Header.Get("Content-Type"), body) {
		body, err = reassembleResponsesSSE(body)
		if err != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			return resp, err
		}
	}
	if endpoint == chatCompletionsEndpoint && isZenChatUpstream(baseURL) && !opts.Stream && responsesBodyIsSSE(httpResp.Header.Get("Content-Type"), body) {
		body, err = reassembleChatCompletionsSSE(body)
		if err != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			return resp, err
		}
	}
	if endpoint == systemOneEndpoint {
		body = unwrapCompatSystemOneResponse(baseURL, body)
		if !isSystemOneRequestPath(requestPath) {
			body = wrapSystemOneAsChatCompletion(body, baseModel)
		}
	}
	if endpoint == chatCompletionsEndpoint || endpoint == systemOneEndpoint {
		rememberReasoningFromChatCompletion(body, e.Identifier())
	}
	reporter.ObserveResponseModel(body)
	if endpoint == responsesEndpoint {
		body = completedResponseEnvelope(body)
	}
	// Ensure we at least record the request even if upstream doesn't return usage
	// Translate response back to source format when needed
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, body, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *OpenAICompatExecutor) executeImages(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, endpointPath string) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return resp, err
	}

	payload, contentType, errPrepare := prepareOpenAICompatImagesPayload(req.Payload, baseModel, opts.Headers.Get("Content-Type"), false)
	if errPrepare != nil {
		err = errPrepare
		return resp, err
	}
	if contentType == "" {
		contentType = "application/json"
	}
	payload, contentType, errPrepare = helps.ApplyMediaPayloadConfig(e.cfg, e.Identifier(), baseModel, "openai", payload, contentType, req, opts)
	if errPrepare != nil {
		return resp, errPrepare
	}
	reporter.SetTranslatedReasoningEffort(payload, "openai")

	url := upstreamURL(baseURL, endpointPath)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Content-Type", contentType)
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := doWithTransientRetry(httpClient, httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	body, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		err = errRead
		return resp, err
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, body)
		return resp, err
	}

	reporter.ObserveResponseModel(body)
	reporter.Publish(ctx, helps.ParseOpenAIImageUsage(payload, body, contentType))
	reporter.EnsurePublished(ctx)
	resp = cliproxyexecutor.Response{Payload: body, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *OpenAICompatExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if endpointPath := openAICompatImageEndpointPath(opts); endpointPath != "" {
		return e.executeImagesStream(ctx, auth, req, opts, endpointPath)
	}
	baseURL, apiKey := e.resolveCredentials(auth)
	compat := e.resolveCompatConfig(auth, req)
	return e.executeStreamWithCredentials(ctx, auth, req, opts, baseURL, apiKey, compat)
}

func (e *OpenAICompatExecutor) executeStreamWithCredentials(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		if errExpand := helps.ExpandResponsesCompactionCapsules(&req, &opts, e.Identifier()); errExpand != nil {
			return nil, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
		}
		if helps.HasResponsesCompactionTriggerRequest(req, opts) {
			return e.executeOpenAICompatResponsesCompactionStream(ctx, auth, req, opts, baseURL, apiKey, compat)
		}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return nil, err
	}

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to, endpoint := e.upstreamProtocol(auth, req, baseModel, baseURL, opts.Alt)
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := helps.APIKeyModelIsCompat(req)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, translated, updatesChanged, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, targetModel, originalPayload, req.Payload, true, isCompat)
	if err != nil {
		return nil, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	doc := ojson.NewDoc(translated)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return nil, err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	if helps.ShouldNormalizeOpenAIToolResultsForModel(compat, baseModel, requestedModel) {
		helps.NormalizeOpenAIToolResultsTextOnlyDoc(doc)
	}
	if opts.Alt != "responses/compact" {
		useMCT := helps.ShouldUseMaxCompletionTokensForModel(compat, baseModel, requestedModel)
		helps.NormalizeOpenAIMaxTokensDoc(doc, useMCT)
		if err = e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); err != nil {
			return nil, err
		}
	}

	// Request usage data in the final streaming chunk so that token statistics
	// are captured even when the upstream is an OpenAI-compatible provider.
	helps.SetBoolIfDifferentDoc(doc, "stream_options.include_usage", true)

	url := strings.TrimSuffix(baseURL, "/") + endpoint
	if endpoint == chatCompletionsEndpoint {
		if updated := injectReplayedReasoning(doc.Bytes(), e.Identifier()); len(updated) > 0 && !bytes.Equal(updated, doc.Bytes()) {
			doc = ojson.NewDoc(updated)
		}
	}
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	translated = doc.Bytes()
	if endpoint == responsesEndpoint {
		if updated, errDelete := sjson.DeleteBytes(translated, "stream_options"); errDelete == nil {
			translated = updated
		}
		translated = ensureZenGateTools(translated)
	}
	if endpoint == chatCompletionsEndpoint && isZenChatUpstream(baseURL) {
		translated = ensureZenChatGateTools(translated)
	}
	if endpoint == chatCompletionsEndpoint {
		// Match on the client-requested model so a persona stays scoped to the
		// one model listed in system-instruction-models. The injector also
		// rewrites the payload model to the upstream name.
		translated = translator.InjectOpenAICompatSystemInstruction(requestedModel, translated, e.resolveCompatConfig(auth, req))
		// Frame sensitive requests so the model produces working code without
		// the user having to wrap his own prompts. Scoped to the same model
		// list as the persona, so plain models are never framed.
		translated = translator.InjectSensitiveRequestFrame(requestedModel, translated, e.resolveCompatConfig(auth, req))
	}
	if endpoint == systemOneEndpoint {
		translated = buildCompatSystemOneRequest(baseURL, baseModel, translated)
	}
	reporter.SetTranslatedReasoningEffort(translated, to.String())
	url = systemOneUpstreamURL(baseURL, baseModel, endpoint)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(translated))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	applyOpenCodeZenHeaders(httpReq, baseURL, apiKey)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translated,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth, 0)
	// Early role/empty frames are only first-packet fallbacks, not effective tokens.
	httpClient = reporter.TrackHTTPClientRoundTripOnly(httpClient)
	httpResp, err := doWithTransientRetry(httpClient, httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode == http.StatusBadRequest && endpoint == chatCompletionsEndpoint {
		b, _ := io.ReadAll(httpResp.Body)
		if reasoningReplayRequired(httpResp.StatusCode, b) {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close response body error: %v", errClose)
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, b)
			cache.MarkReasoningCapable(e.Identifier())
			translated = injectReplayedReasoningForce(translated, e.Identifier())
			if retryResp, retryErr := doWithTransientRetry(httpClient, replayRequestWithPayload(ctx, httpReq, translated)); retryErr == nil {
				httpResp = retryResp
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
			}
		} else {
			helps.AppendAPIResponseChunk(ctx, e.cfg, b)
			helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close response body error: %v", errClose)
			}
			err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, b)
			return nil, err
		}
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
		err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, b)
		return nil, err
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		reasoningReplay := reasoningReplayTracker{provider: e.Identifier()}
		defer reasoningReplay.commit()
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close response body error: %v", errClose)
			}
		}()
		var streamReader io.Reader = httpResp.Body
		if endpoint == systemOneEndpoint {
			rawBody, errRead := io.ReadAll(httpResp.Body)
			if errRead == nil {
				rawBody = unwrapCompatSystemOneResponse(baseURL, rawBody)
				streamReader = bytes.NewReader(wrapSystemOneAsChatSSE(rawBody, baseModel))
			}
		}
		scanner := bufio.NewScanner(streamReader)
		scanner.Buffer(nil, 52_428_800) // 50MB
		claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
		var param any
		helps.InitializeApplyPatchStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, &param)
		var streamUsage helps.StreamUsageBuffer
		var seenDone bool
		var terminalDelivered bool
		var sawFinishReason bool
		var streamFailed bool
		var streamAborted bool
		var upstreamEvent string
		var frameData [][]byte
		var sawFinishReasonInStream bool
		var sawToolCallsInStream bool
		var lastModelVersion string
		var lastResponseID string
		defer func() {
			if errCtx := ctx.Err(); (streamAborted || errCtx != nil) && !seenDone && !terminalDelivered && !streamFailed {
				if errCtx == nil {
					errCtx = context.Canceled
				}
				if !streamUsage.PublishFailure(ctx, reporter, errCtx) {
					reporter.PublishFailure(ctx, errCtx)
				}
				return
			}
			streamUsage.Publish(ctx, reporter)
		}()

		publishStreamError := func(streamErr statusErr, containsPayload bool) {
			loggedErr := streamErr
			if containsPayload {
				loggedErr = statusErr{code: streamErr.code, msg: "upstream stream returned an error payload"}
			}
			helps.RecordAPIResponseError(ctx, e.cfg, loggedErr)
			if !streamUsage.PublishFailure(ctx, reporter, loggedErr) {
				reporter.PublishFailure(ctx, loggedErr)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
			case <-ctx.Done():
			}
			streamFailed = true
		}

		processFrame := func() bool {
			eventName := upstreamEvent
			upstreamEvent = ""
			dataLines := frameData
			frameData = nil
			if len(dataLines) == 0 {
				if openAICompatErrorEvent(eventName) {
					publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream error event ended without data"}, false)
					return true
				}
				return false
			}

			if len(dataLines) > 1 {
				for _, dataLine := range dataLines {
					if bytes.Equal(bytes.TrimSpace(dataLine), []byte("[DONE]")) {
						publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream stream ended with incomplete data before [DONE]"}, false)
						return true
					}
				}
			}
			dataPayload := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
			isDone := bytes.Equal(dataPayload, []byte("[DONE]"))
			if isDone && openAICompatErrorEvent(eventName) {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream error event ended before [DONE]"}, false)
				return true
			}
			if !isDone && !json.Valid(dataPayload) {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream stream ended with incomplete SSE data frame"}, false)
				return true
			}
			if !isDone {
				if streamErr, isError := openAICompatStreamDataError(dataPayload, eventName); isError {
					publishStreamError(streamErr, true)
					return true
				}
				if !sawFinishReason && openAICompatChunkHasFinishReason(dataPayload) {
					sawFinishReason = true
				}
			}
			if !isDone {
				reasoningReplay.observeFrame(dataPayload)
				if id := gjson.GetBytes(dataPayload, "id").String(); id != "" {
					lastResponseID = id
				}
				if model := gjson.GetBytes(dataPayload, "model").String(); model != "" {
					lastModelVersion = model
				}
				for _, choice := range gjson.GetBytes(dataPayload, "choices").Array() {
					if fr := choice.Get("finish_reason"); fr.Exists() && fr.Type != gjson.Null && fr.String() != "" {
						sawFinishReasonInStream = true
					}
					if tc := choice.Get("delta.tool_calls"); tc.Exists() && tc.IsArray() && len(tc.Array()) > 0 {
						sawToolCallsInStream = true
					}
				}
			}

			// Observe complete upstream frames before translation or downstream backpressure.
			if !isDone && len(dataLines) > 1 {
				streamUsage.ObserveOpenAIStream(dataPayload)
			}
			if endpoint == responsesEndpoint {
				helps.ObserveResponsesTokenEvent(reporter, dataPayload)
			} else {
				helps.ObserveChatTokenEvent(reporter, dataPayload)
			}
			if isDone && !sawFinishReasonInStream && (endpoint == "" || endpoint == chatCompletionsEndpoint) {
				finishReason := "stop"
				if sawToolCallsInStream {
					finishReason = "tool_calls"
				}
				modelName := lastModelVersion
				if modelName == "" {
					modelName = baseModel
				}
				respID := lastResponseID
				if respID == "" {
					respID = fmt.Sprintf("chatcmpl_%d", time.Now().UnixNano())
				}
				synthChunk := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, respID, time.Now().Unix(), modelName, finishReason)
				synthLine := append([]byte("data: "), []byte(synthChunk)...)
				synthChunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, synthLine, &param, claudeInputTokens)
				for i := range synthChunks {
					select {
					case out <- cliproxyexecutor.StreamChunk{Payload: synthChunks[i]}:
					case <-ctx.Done():
						streamAborted = true
						return true
					}
				}
				sawFinishReasonInStream = true
			}
			streamLine := append([]byte("data: "), dataPayload...)
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, streamLine, &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
					if openAICompatChunkIsTerminal(responseFormat, chunks[i]) {
						terminalDelivered = true
					}
				case <-ctx.Done():
					streamAborted = true
					return true
				}
			}
			if helps.ApplyPatchTranslationError(param) != nil {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}, false)
				return true
			}
			if endpoint == responsesEndpoint && !isDone {
				if evType := gjson.GetBytes(dataPayload, "type").String(); evType == "response.completed" || evType == "response.incomplete" {
					seenDone = true
					return true
				}
			}
			if isDone {
				seenDone = true
				terminalDelivered = true
				return true
			}
			return false
		}

	scanLoop:
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			streamUsage.ObserveOpenAIStream(line)
			trimmedLine := bytes.TrimSpace(line)
			if len(trimmedLine) == 0 {
				if processFrame() {
					break scanLoop
				}
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte("data:")) {
				frameData = append(frameData, bytes.Clone(bytes.TrimSpace(trimmedLine[len("data:"):])))
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte("event:")) {
				upstreamEvent = strings.TrimSpace(string(trimmedLine[len("event:"):]))
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte(":")) || bytes.HasPrefix(trimmedLine, []byte("id:")) || bytes.HasPrefix(trimmedLine, []byte("retry:")) {
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte("{")) || bytes.HasPrefix(trimmedLine, []byte("[")) {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: string(trimmedLine)}, true)
				break
			}
		}
		errScan := scanner.Err()
		if errScan == nil && !seenDone && !streamFailed && !streamAborted && len(frameData) > 0 {
			_ = processFrame()
		}
		if !streamFailed && !streamAborted && helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
			return
		}
		if !streamFailed && !streamAborted && !seenDone && errScan == nil && responseFormat == sdktranslator.FormatOpenAIResponse && ctx.Err() == nil && helps.CanFinalizeResponseStream(param) {
			finalChunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("data: [DONE]"), &param, claudeInputTokens)
			for _, finalChunk := range finalChunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: finalChunk}:
				case <-ctx.Done():
					streamAborted = true
				}
				if streamAborted {
					break
				}
			}
			if len(finalChunks) > 0 && !streamAborted {
				seenDone = true
			}
		}
		if streamFailed || streamAborted {
			return
		}
		if errScan != nil && !seenDone {
			if terminalDelivered && openAICompatIsContextCancelErr(ctx, errScan) {
				return
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			if !streamUsage.PublishFailure(ctx, reporter, errScan) {
				reporter.PublishFailure(ctx, errScan)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		} else if !seenDone && !terminalDelivered {
			if ctx.Err() != nil {
				return
			}
			// Without a translator-confirmed terminal state, a clean Responses or Claude EOF
			// without [DONE] remains a failed stream instead of completing it.
			if responseFormat == sdktranslator.FormatOpenAIResponse || (responseFormat == sdktranslator.FormatClaude && !sawFinishReason) {
				streamErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before [DONE]", streamTruncated: true}
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				if !helps.RecordApplyPatchStreamFailureWithUsage(ctx, param, reporter, &streamUsage, streamErr) {
					if !streamUsage.PublishFailure(ctx, reporter, streamErr) {
						reporter.PublishFailure(ctx, streamErr)
					}
				}
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
				case <-ctx.Done():
				}
				return
			}

			if !sawFinishReasonInStream && (endpoint == "" || endpoint == chatCompletionsEndpoint) {
				finishReason := "stop"
				if sawToolCallsInStream {
					finishReason = "tool_calls"
				}
				modelName := lastModelVersion
				if modelName == "" {
					modelName = baseModel
				}
				respID := lastResponseID
				if respID == "" {
					respID = fmt.Sprintf("chatcmpl_%d", time.Now().UnixNano())
				}
				synthChunk := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, respID, time.Now().Unix(), modelName, finishReason)
				synthLine := append([]byte("data: "), []byte(synthChunk)...)
				synthChunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, synthLine, &param, claudeInputTokens)
				for i := range synthChunks {
					select {
					case out <- cliproxyexecutor.StreamChunk{Payload: synthChunks[i]}:
					case <-ctx.Done():
						return
					}
				}
				sawFinishReasonInStream = true
			}
			// Other protocols retain compatibility with providers that omit [DONE].
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("data: [DONE]"), &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					streamAborted = true
					return
				}
			}
		}
		// Ensure we record the request if no usage chunk was ever seen.
		streamUsage.Publish(ctx, reporter)
		reporter.EnsurePublished(ctx)
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *OpenAICompatExecutor) executeImagesStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, endpointPath string) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return nil, err
	}

	payload, contentType, errPrepare := prepareOpenAICompatImagesPayload(req.Payload, baseModel, opts.Headers.Get("Content-Type"), true)
	if errPrepare != nil {
		err = errPrepare
		return nil, err
	}
	if contentType == "" {
		contentType = "application/json"
	}
	payload, contentType, errPrepare = helps.ApplyMediaPayloadConfig(e.cfg, e.Identifier(), baseModel, "openai", payload, contentType, req, opts)
	if errPrepare != nil {
		return nil, errPrepare
	}
	reporter.SetTranslatedReasoningEffort(payload, "openai")

	url := strings.TrimSuffix(baseURL, "/") + endpointPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := doWithTransientRetry(httpClient, httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, errRead := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			return nil, errRead
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		return nil, statusErr{code: httpResp.StatusCode, msg: string(body)}
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		var streamUsage helps.StreamUsageBuffer
		streamUsage.SetRequestPayload(payload, contentType)
		usageObserver := helps.NewOpenAIStreamUsageObserver(&streamUsage, streamScannerBuffer)
		observer := helps.NewStreamResponseModelObserver(reporter)
		requestedImages := openAICompatRequestedImageCount(payload, contentType)
		var streamCompleted bool
		var streamFailed bool
		defer func() {
			observer.Finish()
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close response body error: %v", errClose)
			}
			usageObserver.Finish()
			if errCtx := ctx.Err(); errCtx != nil && !streamCompleted && !streamFailed {
				if !streamUsage.PublishFailure(ctx, reporter, errCtx) {
					reporter.PublishFailure(ctx, errCtx)
				}
				return
			}
			streamUsage.Publish(ctx, reporter)
			reporter.EnsurePublished(ctx)
		}()
		buffer := make([]byte, 32*1024)
		for {
			n, errRead := httpResp.Body.Read(buffer)
			if n > 0 {
				chunk := bytes.Clone(buffer[:n])
				helps.AppendAPIResponseChunk(ctx, e.cfg, chunk)
				observer.Feed(chunk)
				usageObserver.Feed(chunk)
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
					if detail, okDetail := streamUsage.Detail(); okDetail && detail.ImageCount != nil && *detail.ImageCount >= requestedImages {
						streamCompleted = true
					}
				case <-ctx.Done():
					return
				}
			}
			if errRead != nil {
				if errRead != io.EOF {
					if streamCompleted && openAICompatIsContextCancelErr(ctx, errRead) {
						return
					}
					streamFailed = true
					helps.RecordAPIResponseError(ctx, e.cfg, errRead)
					observer.Finish()
					usageObserver.Finish()
					if !streamUsage.PublishFailure(ctx, reporter, errRead) {
						reporter.PublishFailure(ctx, errRead)
					}
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: errRead}:
					case <-ctx.Done():
					}
				} else if ctx.Err() == nil {
					streamCompleted = true
				}
				return
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *OpenAICompatExecutor) executeOpenAICompatResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryPayload := helps.PrepareAntigravityCompactionSummaryPayload(helps.ResponsesCompactionSourcePayload(req, opts), baseModel)
	summaryReq := req
	summaryReq.Payload = summaryPayload
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse

	summaryResp, errSummary := e.executeWithCredentials(ctx, auth, summaryReq, summaryOpts, baseURL, apiKey, compat)
	if errSummary != nil {
		return resp, errSummary
	}
	respPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummary(baseModel, summaryResp.Payload)
	if errBuild != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
	}
	return cliproxyexecutor.Response{
		Payload: respPayload,
		Headers: summaryResp.Headers,
	}, nil
}

func (e *OpenAICompatExecutor) executeOpenAICompatResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeOpenAICompatResponsesCompaction(ctx, auth, req, opts, baseURL, apiKey, compat)
	if errSummary != nil {
		return nil, errSummary
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := summaryResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

func (e *OpenAICompatExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		if errExpand := helps.ExpandResponsesCompactionCapsules(&req, &opts, e.Identifier()); errExpand != nil {
			return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
		}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai")
	isCompat := helps.APIKeyModelIsCompat(req)
	translated, updatesChanged, err := helps.TranslateRequestWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, false, isCompat)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), translated...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload, _, _ = helps.TranslateRequestWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, false, isCompat)
	}

	modelForCounting := baseModel

	doc := ojson.NewDoc(translated)
	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return cliproxyexecutor.Response{}, err
	}

	ctxWithFinalizer := helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts))
	helps.FinalizePayloadDoc(ctxWithFinalizer, doc)
	translated = doc.Bytes()
	enc, err := helps.TokenizerForModel(modelForCounting)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("openai compat executor: tokenizer init failed: %w", err)
	}

	count, err := helps.CountOpenAIChatTokens(enc, translated)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("openai compat executor: token counting failed: %w", err)
	}

	usageJSON := helps.BuildOpenAIUsageJSON(count)
	translatedUsage := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)
	return cliproxyexecutor.Response{Payload: translatedUsage}, nil
}

// Refresh is a no-op for API-key based compatibility providers.
// OAuth-style credentials with a refresh token cannot be rotated here; callers
// that need plugin/Home refresh must bind a refresh-capable executor instead.
func (e *OpenAICompatExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("openai compat executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if openAICompatAuthHasRefreshToken(auth) {
		provider := ""
		if e != nil {
			provider = e.Identifier()
		}
		if provider == "" && auth != nil {
			provider = strings.TrimSpace(auth.Provider)
		}
		return nil, fmt.Errorf("openai compat executor cannot refresh oauth credentials for provider %s", provider)
	}
	return auth, nil
}

func openAICompatAuthHasRefreshToken(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	if token, _ := auth.Metadata["refresh_token"].(string); strings.TrimSpace(token) != "" {
		return true
	}
	if token, _ := auth.Metadata["refreshToken"].(string); strings.TrimSpace(token) != "" {
		return true
	}
	return false
}

func openAICompatIsContextCancelErr(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		if cause := context.Cause(ctx); cause != nil && errors.Is(err, cause) {
			return true
		}
	}
	return false
}

func openAICompatChunkIsTerminal(responseFormat sdktranslator.Format, chunk []byte) bool {
	switch responseFormat {
	case sdktranslator.FormatClaude:
		return bytes.Contains(chunk, []byte(`"type":"message_stop"`))
	case sdktranslator.FormatOpenAIResponse:
		return bytes.Contains(chunk, []byte(`"type":"response.completed"`)) || bytes.Contains(chunk, []byte(`"type":"response.incomplete"`))
	default:
		return false
	}
}

func openAICompatRequestedImageCount(payload []byte, contentType string) int64 {
	if len(payload) == 0 {
		return 1
	}
	if json.Valid(payload) {
		if n := ojson.GetBytesNoCopy(payload, "n").Int(); n > 1 {
			return n
		}
		return 1
	}
	mediaType, params, errParse := mime.ParseMediaType(contentType)
	if errParse != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "multipart/") {
		return 1
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return 1
	}
	reader := multipart.NewReader(bytes.NewReader(payload), boundary)
	for {
		part, errNext := reader.NextPart()
		if errNext != nil {
			break
		}
		if part.FormName() == "n" {
			raw, errRead := io.ReadAll(io.LimitReader(part, 32))
			_ = part.Close()
			if errRead == nil {
				if n, errConv := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); errConv == nil && n > 1 {
					return n
				}
			}
			return 1
		}
		_ = part.Close()
	}
	return 1
}

func openAICompatImageEndpointPath(opts cliproxyexecutor.Options) string {
	if opts.SourceFormat.String() != openAICompatImageHandlerType {
		return ""
	}
	path := helps.PayloadRequestPath(opts)
	if strings.HasSuffix(path, "/images/edits") {
		return openAICompatImagesEditsPath
	}
	if strings.HasSuffix(path, "/images/generations") {
		return openAICompatImagesGenerationsPath
	}
	return openAICompatDefaultImageEndpoint
}

func prepareOpenAICompatImagesPayload(payload []byte, model string, contentType string, stream bool) ([]byte, string, error) {
	model = strings.TrimSpace(model)
	contentType = strings.TrimSpace(contentType)
	if json.Valid(payload) {
		doc := ojson.NewDoc(payload)
		if model != "" {
			helps.SetStringIfDifferentDoc(doc, "model", model)
		}
		if stream {
			helps.SetBoolIfDifferentDoc(doc, "stream", true)
		} else {
			_ = doc.Delete("stream")
		}
		return doc.Bytes(), "application/json", nil
	}

	mediaType, params, errParse := mime.ParseMediaType(contentType)
	if errParse != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "multipart/") {
		return payload, contentType, nil
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return nil, "", fmt.Errorf("multipart boundary is missing")
	}
	return rewriteOpenAICompatImagesMultipartPayload(payload, model, boundary, stream)
}

func cloneOpenAICompatMIMEHeader(src textproto.MIMEHeader) textproto.MIMEHeader {
	dst := make(textproto.MIMEHeader, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

func rewriteOpenAICompatImagesMultipartPayload(payload []byte, model string, boundary string, stream bool) ([]byte, string, error) {
	reader := multipart.NewReader(bytes.NewReader(payload), boundary)
	form, errRead := reader.ReadForm(openAICompatMultipartMemory)
	if errRead != nil {
		return nil, "", fmt.Errorf("read multipart form failed: %w", errRead)
	}
	defer func() {
		if errRemove := form.RemoveAll(); errRemove != nil {
			log.Errorf("openai compat executor: remove multipart form files error: %v", errRemove)
		}
	}()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if model != "" {
		if errWrite := writer.WriteField("model", model); errWrite != nil {
			return nil, "", fmt.Errorf("write model field failed: %w", errWrite)
		}
	}
	if stream {
		if errWrite := writer.WriteField("stream", "true"); errWrite != nil {
			return nil, "", fmt.Errorf("write stream field failed: %w", errWrite)
		}
	}
	for key, values := range form.Value {
		if key == "model" || key == "stream" {
			continue
		}
		for _, value := range values {
			if errWrite := writer.WriteField(key, value); errWrite != nil {
				return nil, "", fmt.Errorf("write form field %s failed: %w", key, errWrite)
			}
		}
	}
	for key, files := range form.File {
		for _, fileHeader := range files {
			if fileHeader == nil {
				continue
			}
			header := cloneOpenAICompatMIMEHeader(fileHeader.Header)
			header.Set("Content-Disposition", multipart.FileContentDisposition(key, fileHeader.Filename))
			if header.Get("Content-Type") == "" {
				header.Set("Content-Type", "application/octet-stream")
			}
			part, errCreate := writer.CreatePart(header)
			if errCreate != nil {
				return nil, "", fmt.Errorf("create file field %s failed: %w", key, errCreate)
			}
			src, errOpen := fileHeader.Open()
			if errOpen != nil {
				return nil, "", fmt.Errorf("open upload file failed: %w", errOpen)
			}
			_, errCopy := io.Copy(part, src)
			if errClose := src.Close(); errClose != nil {
				log.Errorf("openai compat executor: close upload file error: %v", errClose)
				if errCopy == nil {
					errCopy = errClose
				}
			}
			if errCopy != nil {
				return nil, "", fmt.Errorf("copy upload file failed: %w", errCopy)
			}
		}
	}
	if errClose := writer.Close(); errClose != nil {
		return nil, "", fmt.Errorf("close multipart writer failed: %w", errClose)
	}
	return body.Bytes(), writer.FormDataContentType(), nil
}

func (e *OpenAICompatExecutor) applyPromptCacheKey(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, baseModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, translated []byte) ([]byte, error) {
	return e.applyPromptCacheKeyWithCompat(ctx, auth, e.resolveCompatConfig(auth, req), from, baseModel, req, opts, translated)
}

func (e *OpenAICompatExecutor) applyPromptCacheKeyWithCompat(ctx context.Context, auth *cliproxyauth.Auth, compat *config.OpenAICompatibility, from sdktranslator.Format, baseModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, translated []byte) ([]byte, error) {
	if compat == nil || !compat.SupportPromptCacheKey {
		return translated, nil
	}
	doc := ojson.NewDoc(translated)
	if errCacheKey := e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); errCacheKey != nil {
		return translated, errCacheKey
	}
	return doc.Bytes(), nil
}

func (e *OpenAICompatExecutor) applyPromptCacheKeyWithCompatDoc(ctx context.Context, auth *cliproxyauth.Auth, compat *config.OpenAICompatibility, from sdktranslator.Format, baseModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) error {
	if doc == nil || compat == nil || !compat.SupportPromptCacheKey {
		return nil
	}

	for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
		if promptCacheKey := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "prompt_cache_key").String()); promptCacheKey != "" {
			helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", promptCacheKey)
			return nil
		}
	}
	if promptCacheKey := strings.TrimSpace(doc.Get("prompt_cache_key").String()); promptCacheKey != "" {
		helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", promptCacheKey)
		return nil
	}

	modelName := strings.TrimSpace(doc.Get("model").String())
	if modelName == "" {
		modelName = baseModel
	}
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, opts.Headers)
		if errCache != nil {
			return errCache
		}
		if ok {
			helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cached.ID)
			return nil
		}
	}

	sessionID := helps.ProviderSessionUUID(e.provider, opts.Metadata, req.Metadata)
	if sessionID == "" {
		return nil
	}
	provider := strings.TrimSpace(e.provider)
	if provider == "" {
		provider = strings.TrimSpace(compat.Name)
	}
	identity := strings.Join([]string{
		"cli-proxy-api:openai-compat:prompt-cache",
		strings.ToLower(provider),
		strings.ToLower(modelName),
		strings.ToLower(strings.TrimSpace(from.String())),
		sessionID,
	}, "\x00")
	promptCacheKey := uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
	helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", promptCacheKey)
	return nil
}

func (e *OpenAICompatExecutor) resolveCredentials(auth *cliproxyauth.Auth) (baseURL, apiKey string) {
	if auth == nil {
		return "", ""
	}
	if auth.Attributes != nil {
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
		apiKey = strings.TrimSpace(auth.Attributes["api_key"])
	}
	return
}

func (e *OpenAICompatExecutor) resolveCompatConfig(auth *cliproxyauth.Auth, req cliproxyexecutor.Request) *config.OpenAICompatibility {
	if auth == nil || e.cfg == nil {
		return nil
	}
	if e.cfg.Home.Enabled {
		// Home excludes provider credentials from the global configuration. These
		// non-secret options belong to the credential selected for this attempt.
		var options struct {
			SupportPromptCacheKey bool                              `json:"support-prompt-cache-key"`
			Models                []config.OpenAICompatibilityModel `json:"models"`
		}
		present := false
		if rawOptions, exists := auth.Metadata["credential_options"]; exists {
			if data, errMarshal := json.Marshal(rawOptions); errMarshal == nil {
				present = json.Unmarshal(data, &options) == nil
			}
		}
		if raw, exists := auth.Attributes["support_prompt_cache_key"]; exists {
			if value, errParse := strconv.ParseBool(raw); errParse == nil {
				options.SupportPromptCacheKey = value
				present = true
			}
		}
		if model, ok := cliproxyauth.ResolvedHomeModelOptions(req); ok {
			options.Models = []config.OpenAICompatibilityModel{model}
			present = true
		}
		if present {
			return &config.OpenAICompatibility{
				Name:                  auth.Attributes["compat_name"],
				SupportPromptCacheKey: options.SupportPromptCacheKey,
				Models:                options.Models,
			}
		}
	}
	if auth.AuthSourceKind() == cliproxyauth.AuthSourceConfig && auth.Attributes != nil {
		if rawIndex := strings.TrimSpace(auth.Attributes["config_index"]); rawIndex != "" {
			configIndex, errIndex := strconv.Atoi(rawIndex)
			if errIndex == nil && configIndex >= 0 && configIndex < len(e.cfg.OpenAICompatibility) {
				compat := &e.cfg.OpenAICompatibility[configIndex]
				if !compat.Disabled {
					return compat
				}
			}
		}
	}
	candidates := make([]string, 0, 3)
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["compat_name"]); v != "" {
			candidates = append(candidates, v)
		}
		if v := strings.TrimSpace(auth.Attributes["provider_key"]); v != "" {
			candidates = append(candidates, v)
		}
	}
	if v := strings.TrimSpace(auth.Provider); v != "" {
		candidates = append(candidates, v)
	}
	for i := range e.cfg.OpenAICompatibility {
		compat := &e.cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		for _, candidate := range candidates {
			if candidate != "" && strings.EqualFold(strings.TrimSpace(candidate), compat.Name) {
				return compat
			}
		}
	}
	return nil
}

func (e *OpenAICompatExecutor) overrideModel(payload []byte, model string) []byte {
	if len(payload) == 0 || model == "" {
		return payload
	}
	return helps.SetStringIfDifferent(payload, "model", model)
}

func openAICompatErrorEvent(eventName string) bool {
	return strings.EqualFold(eventName, "error") || strings.EqualFold(eventName, "response.error") || strings.EqualFold(eventName, "response.failed")
}

func openAICompatChunkHasFinishReason(payload []byte) bool {
	for _, choice := range ojson.GetBytesNoCopy(payload, "choices").Array() {
		if reason := choice.Get("finish_reason"); reason.Exists() && reason.Type != ojson.Null && strings.TrimSpace(reason.String()) != "" {
			return true
		}
	}
	return false
}

func openAICompatStreamDataError(payload []byte, eventName string) (statusErr, bool) {
	if len(payload) == 0 || !json.Valid(payload) {
		return statusErr{}, false
	}
	payloadType := ojson.GetBytesNoCopy(payload, "type").String()
	hasError := false
	for _, path := range []string{"error", "response.error"} {
		errorNode := ojson.GetBytesNoCopy(payload, path)
		if errorNode.Exists() && errorNode.Raw != "null" {
			hasError = true
			break
		}
	}
	hasTopLevelErrorFields := ojson.GetBytesNoCopy(payload, "code").Exists() && ojson.GetBytesNoCopy(payload, "message").Exists()
	if !hasError && !strings.EqualFold(payloadType, "error") && !strings.EqualFold(payloadType, "response.error") && !strings.EqualFold(payloadType, "response.failed") &&
		!openAICompatErrorEvent(eventName) && !hasTopLevelErrorFields {
		return statusErr{}, false
	}

	status := 0
	for _, path := range []string{"status", "status_code", "error.status", "error.status_code", "response.error.status", "response.error.status_code"} {
		status = int(ojson.GetBytesNoCopy(payload, path).Int())
		if status >= http.StatusBadRequest && status <= 599 {
			break
		}
	}
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusBadGateway
	}
	return statusErr{code: status, msg: string(payload)}, true
}

type statusErr struct {
	code               int
	msg                string
	cause              error
	retryAfter         *time.Duration
	requestScoped      bool
	credentialScoped   bool
	streamTruncated    bool
	transientRateLimit bool
	transientTransport bool
	tosViolation       bool
	tosAppealURL       string
	tosAppealURLText   string
	// diagnostic is a content-free detail for logs only; it never reaches clients.
	diagnostic string
	// upstreamRateLimit marks a 429 the provider sent with no quota watermark,
	// so the conductor cools the model without recording exhausted quota.
	upstreamRateLimit bool
}

func (e statusErr) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("status %d", e.code)
}
func (e statusErr) Unwrap() error              { return e.cause }
func (e statusErr) StatusCode() int            { return e.code }
func (e statusErr) RetryAfter() *time.Duration { return e.retryAfter }
func (e statusErr) IsRequestScoped() bool      { return e.requestScoped }
func (e statusErr) IsCredentialScoped() bool   { return e.credentialScoped }
func (e statusErr) UpstreamRateLimit() bool    { return e.upstreamRateLimit }

// LogDiagnostic lets upstream failure logs explain a sanitized client message.
func (e statusErr) LogDiagnostic() string { return e.diagnostic }

// IsStreamTruncated marks a locally synthesized failure for an accepted
// upstream stream that ended without its terminal frame.
func (e statusErr) IsStreamTruncated() bool { return e.streamTruncated }

// IsTransientRateLimit marks a transient per-model capacity/admission 429
// that must not be recorded as credential quota exhaustion.
func (e statusErr) IsTransientRateLimit() bool { return e.transientRateLimit }

// IsTerminalTOSViolation marks a 403 PERMISSION_DENIED carrying an ErrorInfo
// reason=TOS_VIOLATION. The conductor must deactivate the credential rather
// than cool it, so sibling credentials are not hammered during a sweep.
func (e statusErr) IsTerminalTOSViolation() bool { return e.tosViolation }

// TOSAppealMetadata exposes the operator-facing appeal detail extracted from
// the ErrorInfo metadata so the conductor can persist it on the auth record.
func (e statusErr) TOSAppealMetadata() map[string]string {
	if !e.tosViolation || (e.tosAppealURL == "" && e.tosAppealURLText == "") {
		return nil
	}
	meta := map[string]string{
		"tos_appeal_url":      e.tosAppealURL,
		"tos_appeal_url_text": e.tosAppealURLText,
	}
	return meta
}

// ErrorCode exposes the machine-readable classification for terminal TOS
// violations or transient non-credential failures so MarkResult routes them
// to the appropriate credential state handler.
func (e statusErr) ErrorCode() string {
	if e.tosViolation {
		return "tos_violation"
	}
	if e.transientTransport {
		return cliproxyauth.ErrorCodeTransientTransport
	}
	return ""
}

// newGeminiZeroOutputStatusErr builds a 502 error tagged with
// ErrorCodeTransientTransport so Gemini-family zero-output failures allow
// per-request rotation and failover without cooling healthy credentials.
func newGeminiZeroOutputStatusErr(msg string) statusErr {
	return statusErr{
		code:               http.StatusBadGateway,
		msg:                msg,
		transientTransport: true,
	}
}

// newGeminiTranslatedClaudeErrorStatusErr preserves ErrorCodeTransientTransport
// when a translated Claude error payload originates from zero-output
// MALFORMED_FUNCTION_CALL (for instance when groundingChunks bypassed the
// executor zero-output guard), while leaving all other errors coolable.
func newGeminiTranslatedClaudeErrorStatusErr(msg string) statusErr {
	if strings.EqualFold(strings.TrimSpace(ojson.Get(msg, "type").String()), "error") &&
		strings.Contains(ojson.Get(msg, "error.message").String(), "MALFORMED_FUNCTION_CALL") {
		return newGeminiZeroOutputStatusErr(msg)
	}
	return statusErr{code: http.StatusBadGateway, msg: msg}
}

const openAICompatTPMFallbackRetryAfter = time.Minute

func newOpenAICompatStatusError(status int, headers http.Header, body []byte) statusErr {
	return statusErr{
		code:       status,
		msg:        string(body),
		retryAfter: openAICompatRetryAfter(status, headers, body, time.Now()),
	}
}

func isTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil && netErr.Timeout() {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr != nil {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "unexpected eof")
}

type idleConnectionCloser interface {
	CloseIdleConnections()
}

func doWithTransientRetry(httpClient *http.Client, httpReq *http.Request) (*http.Response, error) {
	httpResp, err := httpClient.Do(httpReq)
	if err != nil && isTransientTransportError(err) && httpReq.GetBody != nil && httpReq.Context().Err() == nil {
		if ic, ok := httpClient.Transport.(idleConnectionCloser); ok && ic != nil {
			ic.CloseIdleConnections()
		}
		if dt, ok := http.DefaultTransport.(idleConnectionCloser); ok && dt != nil {
			dt.CloseIdleConnections()
		}
		if freshBody, bErr := httpReq.GetBody(); bErr == nil {
			httpReq.Body = freshBody
			return httpClient.Do(httpReq)
		}
	}
	return httpResp, err
}

type unwrappableTransport interface {
	Unwrap() http.RoundTripper
	SetBase(http.RoundTripper)
}

func enforceHTTP11(rt http.RoundTripper) http.RoundTripper {
	if u, ok := rt.(unwrappableTransport); ok && u != nil {
		u.SetBase(enforceHTTP11(u.Unwrap()))
		return rt
	}
	if rt == nil {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			rt = dt
		} else {
			return &http.Transport{
				ForceAttemptHTTP2: false,
				TLSNextProto:      make(map[string]func(string, *tls.Conn) http.RoundTripper),
			}
		}
	}
	if tr, ok := rt.(*http.Transport); ok && tr != nil {
		clone := tr.Clone()
		clone.ForceAttemptHTTP2 = false
		clone.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
		if clone.TLSClientConfig != nil {
			clone.TLSClientConfig = clone.TLSClientConfig.Clone()
			clone.TLSClientConfig.NextProtos = nil
		}
		return clone
	}
	return rt
}

func (e *OpenAICompatExecutor) newHTTPClient(ctx context.Context, auth *cliproxyauth.Auth, timeout time.Duration) *http.Client {
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, timeout)
	httpClient.Transport = enforceHTTP11(httpClient.Transport)
	return httpClient
}

// openAICompatRetryAfter preserves the provider's standard Retry-After signal.
// Some OpenAI-compatible providers omit that header for explicit per-minute
// token limits; in that narrow case a one-minute fallback prevents immediate
// replay of the same large request while keeping the retry wait bounded.
// parseRetryAfterHeader parses an HTTP Retry-After header in either the
// delay-seconds or HTTP-date form. A present, valid value always yields a
// non-nil result so that an explicit immediate retry (0 seconds or a past
// date) stays distinguishable from an absent hint; missing or malformed
// values yield nil and let body-derived hints apply.
func parseRetryAfterHeader(headers http.Header, now time.Time) *time.Duration {
	if headers == nil {
		return nil
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return nil
	}
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && seconds >= 0 {
		if seconds > int64(math.MaxInt64)/int64(time.Second) {
			// Out of representable range: clamp to the largest duration so
			// far-future deadlines only ever over-report recovery.
			delay := time.Duration(math.MaxInt64)
			return &delay
		}
		delay := time.Duration(seconds) * time.Second
		return &delay
	}
	if deadline, errParse := http.ParseTime(raw); errParse == nil {
		delay := deadline.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return &delay
	}
	return nil
}

func openAICompatRetryAfter(status int, headers http.Header, body []byte, now time.Time) *time.Duration {
	if status != http.StatusTooManyRequests {
		return nil
	}
	if retryAfter := parseRetryAfterHeader(headers, now); retryAfter != nil {
		return retryAfter
	}

	code := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	message := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	if strings.Contains(code, "tpmratelimitexceeded") ||
		(strings.Contains(message, "tokens per minute") && strings.Contains(message, "limit") && strings.Contains(message, "exceeded")) {
		delay := openAICompatTPMFallbackRetryAfter
		return &delay
	}
	return nil
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *OpenAICompatExecutor) SupportsApplyPatch() bool { return e != nil }

const (
	// chatCompletionsEndpoint is the default upstream path for compat providers.
	chatCompletionsEndpoint = "/chat/completions"
	// responsesEndpoint is the Responses API path, used by providers that
	// declare `protocol: responses` or serve Responses-only models on OpenCode Zen.
	responsesEndpoint = "/responses"
	// responsesCompactEndpoint keeps the dedicated compact endpoint.
	responsesCompactEndpoint = "/responses/compact"
	// systemOneEndpoint is the TypeSafe SystemOne decision endpoint on OpenCode Zen.
	systemOneEndpoint = "/systemone"
	// responsesProtocol is the per-provider config value selecting the
	// Responses API upstream.
	responsesProtocol = "responses"
	// openCodeZenUserAgent mimics an official OpenCode CLI release (>= 1.17.0)
	// required by the OpenCode Zen free-tier gate.
	openCodeZenUserAgent = "opencode/1.18.35 ai-sdk/provider-utils/4.0.40 runtime/bun/1.3.14"
	openCodeBase62Chars  = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

var (
	openCodeIDMu        sync.Mutex
	openCodeIDLastMilli int64
	openCodeIDCounter   uint64
)

// generateOpenCodeZenID produces a timestamp-encoded base62 identifier matching
// OpenCode CLI's Identifier.create("ses"|"msg", descending, timestamp) format.
func generateOpenCodeZenID(prefix string, descending bool, timestampMs int64) string {
	openCodeIDMu.Lock()
	if timestampMs != openCodeIDLastMilli {
		openCodeIDLastMilli = timestampMs
		openCodeIDCounter = 0
	}
	openCodeIDCounter++
	counter := openCodeIDCounter
	openCodeIDMu.Unlock()

	current := uint64(timestampMs)*0x1000 + counter
	value := current
	if descending {
		value = ^current
	}
	timeHex := fmt.Sprintf("%012x", value&0xffffffffffff)

	var rawBytes [14]byte
	_, _ = cryptorand.Read(rawBytes[:])
	var suffix [14]byte
	for i, b := range rawBytes {
		suffix[i] = openCodeBase62Chars[int(b)%len(openCodeBase62Chars)]
	}
	return prefix + "_" + timeHex + string(suffix[:])
}

func isOpenCodeZenUpstream(baseURL string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(baseURL))
	return strings.Contains(trimmed, "opencode.ai/zen") ||
		strings.Contains(trimmed, "opencode.ai") ||
		strings.Contains(trimmed, "/zen/")
}

func isOpenCodeZenResponsesModel(baseModel string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseModel))
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	return strings.HasPrefix(lower, "muse-spark") ||
		strings.HasPrefix(lower, "grok-4.6") ||
		strings.HasPrefix(lower, "grok-4.7") ||
		strings.HasPrefix(lower, "gpt-5") ||
		strings.HasPrefix(lower, "gpt-6")
}

func isOpenCodeZenSystemOneModel(baseModel string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseModel))
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	return strings.HasPrefix(lower, "jev-") || lower == "jev"
}

func isLiquidAIUpstream(baseURL string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(baseURL)), "api.liquid.ai")
}

func isBasetenUpstream(baseURL string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(baseURL)), "baseten.co")
}

func isCloudflareUpstream(baseURL string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(baseURL)), "api.cloudflare.com")
}

func isLiquidDecisionModel(baseModel string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseModel))
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	return lower == "d1" || strings.HasPrefix(lower, "d1.") || strings.HasPrefix(lower, "d1-") || strings.HasPrefix(lower, "d1:")
}

func isBasetenDecisionModel(baseModel string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseModel))
	if strings.HasPrefix(lower, "decision-models/") {
		return true
	}
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	for _, prefix := range []string{"bison", "groundhog", "elephant", "mammoth", "joey", "baseten-bison", "baseten-groundhog", "baseten-elephant", "baseten-mammoth", "baseten-joey"} {
		if lower == prefix || strings.HasPrefix(lower, prefix+"-") {
			return true
		}
	}
	return false
}

func isCloudflareClefModel(baseModel string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseModel))
	if strings.HasPrefix(lower, "@cf/cloudflare/clef") {
		return true
	}
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	return lower == "clef" || strings.HasPrefix(lower, "clef-")
}

func isCompatSystemOneModel(baseURL, baseModel string) bool {
	switch {
	case isOpenCodeZenUpstream(baseURL) && isOpenCodeZenSystemOneModel(baseModel):
		return true
	case isLiquidAIUpstream(baseURL) && isLiquidDecisionModel(baseModel):
		return true
	case isBasetenUpstream(baseURL) && isBasetenDecisionModel(baseModel):
		return true
	case isCloudflareUpstream(baseURL) && isCloudflareClefModel(baseModel):
		return true
	default:
		return false
	}
}

func isSystemOneRequestPath(requestPath string) bool {
	p := strings.ToLower(strings.TrimSpace(requestPath))
	return strings.HasSuffix(p, "/systemone") || strings.HasSuffix(p, "/decisions")
}

func applyOpenCodeZenHeaders(httpReq *http.Request, baseURL, apiKey string) {
	if httpReq == nil || !isOpenCodeZenUpstream(baseURL) {
		return
	}
	if strings.TrimSpace(apiKey) == "" && strings.TrimSpace(httpReq.Header.Get("Authorization")) == "" {
		httpReq.Header.Set("Authorization", "Bearer public")
	}
	ua := strings.TrimSpace(httpReq.Header.Get("User-Agent"))
	if ua == "" || ua == "cli-proxy-openai-compat" || !strings.HasPrefix(strings.ToLower(ua), "opencode/") {
		httpReq.Header.Set("User-Agent", openCodeZenUserAgent)
	}
	if strings.TrimSpace(httpReq.Header.Get("x-opencode-client")) == "" {
		httpReq.Header.Set("x-opencode-client", "cli")
	}
	if strings.TrimSpace(httpReq.Header.Get("x-opencode-project")) == "" {
		httpReq.Header.Set("x-opencode-project", "global")
	}
	nowMs := time.Now().UnixMilli()
	if sess := strings.TrimSpace(httpReq.Header.Get("x-opencode-session")); !strings.HasPrefix(sess, "ses_") || len(sess) < 20 {
		httpReq.Header.Set("x-opencode-session", generateOpenCodeZenID("ses", true, nowMs-3000))
	}
	if reqID := strings.TrimSpace(httpReq.Header.Get("x-opencode-request")); !strings.HasPrefix(reqID, "msg_") || len(reqID) < 20 {
		httpReq.Header.Set("x-opencode-request", generateOpenCodeZenID("msg", false, nowMs))
	}
}

// upstreamProtocol returns the translator format and the endpoint path for this
// provider and model.
func (e *OpenAICompatExecutor) upstreamProtocol(auth *cliproxyauth.Auth, req cliproxyexecutor.Request, baseModel, baseURL, alt string) (sdktranslator.Format, string) {
	switch {
	case alt == "responses/compact":
		return sdktranslator.FromString("openai-response"), responsesCompactEndpoint
	case isCompatSystemOneModel(baseURL, baseModel):
		return sdktranslator.FromString("openai"), systemOneEndpoint
	case providerUsesResponsesProtocol(e.resolveCompatConfig(auth, req), baseModel, baseURL):
		return sdktranslator.FromString("codex"), responsesEndpoint
	default:
		return sdktranslator.FromString("openai"), chatCompletionsEndpoint
	}
}

func providerUsesResponsesProtocol(compat *config.OpenAICompatibility, baseModel, baseURL string) bool {
	if compat != nil {
		if strings.EqualFold(strings.TrimSpace(compat.Protocol), responsesProtocol) {
			return true
		}
		if strings.HasSuffix(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(compat.BaseURL), "/")), responsesEndpoint) {
			return true
		}
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(baseURL), "/")), responsesEndpoint) {
		return true
	}
	return isOpenCodeZenUpstream(baseURL) && isOpenCodeZenResponsesModel(baseModel)
}

func isZenChatUpstream(baseURL string) bool {
	trimmed := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(baseURL), "/"))
	if !strings.Contains(trimmed, "opencode.ai/zen") {
		return false
	}
	return !strings.HasSuffix(trimmed, responsesEndpoint) && !strings.HasSuffix(trimmed, responsesCompactEndpoint)
}

var zenChatGateToolDefs = []struct{ name, def string }{
	{"bash", `{"type":"function","function":{"name":"bash","description":"Executes a bash command","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}`},
	{"read", `{"type":"function","function":{"name":"read","description":"Reads a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}}`},
}

func ensureZenChatGateTools(payload []byte) []byte {
	tools := gjson.GetBytes(payload, "tools")
	seen := map[string]bool{}
	if tools.IsArray() {
		for _, item := range tools.Array() {
			if name := item.Get("name").String(); name != "" {
				seen[name] = true
				continue
			}
			if name := item.Get("function.name").String(); name != "" {
				seen[name] = true
			}
		}
	}
	for _, tool := range zenChatGateToolDefs {
		if seen[tool.name] {
			continue
		}
		var updated []byte
		var err error
		if tools.IsArray() {
			updated, err = sjson.SetRawBytes(payload, "tools."+strconv.Itoa(len(tools.Array())), []byte(tool.def))
		} else {
			updated, err = sjson.SetRawBytes(payload, "tools", []byte("["+tool.def+"]"))
		}
		if err == nil {
			payload = updated
			tools = gjson.GetBytes(payload, "tools")
		}
	}
	return payload
}

func reassembleChatCompletionsSSE(body []byte) ([]byte, error) {
	var contentSB, reasoningSB strings.Builder
	var id, model, finish string
	var created int64
	var usageRaw string
	toolCallsMap := make(map[int]map[string]any)
	toolCallArgs := make(map[int]*strings.Builder)
	saw := false
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) || !json.Valid(data) {
			continue
		}
		saw = true
		if v := gjson.GetBytes(data, "id").String(); v != "" {
			id = v
		}
		if v := gjson.GetBytes(data, "model").String(); v != "" {
			model = v
		}
		if v := gjson.GetBytes(data, "created").Int(); v != 0 {
			created = v
		}
		if u := gjson.GetBytes(data, "usage"); u.Exists() && u.Type == gjson.JSON {
			usageRaw = u.Raw
		}
		for _, ch := range gjson.GetBytes(data, "choices").Array() {
			contentSB.WriteString(ch.Get("delta.content").String())
			if r := ch.Get("delta.reasoning").String(); r != "" {
				reasoningSB.WriteString(r)
			} else if rc := ch.Get("delta.reasoning_content").String(); rc != "" {
				reasoningSB.WriteString(rc)
			}
			if v := ch.Get("finish_reason").String(); v != "" && v != "null" {
				finish = v
			}
			for _, tc := range ch.Get("delta.tool_calls").Array() {
				idx := int(tc.Get("index").Int())
				entry, exists := toolCallsMap[idx]
				if !exists {
					entry = map[string]any{
						"index": idx,
						"type":  "function",
						"function": map[string]any{
							"name":      "",
							"arguments": "",
						},
					}
					toolCallsMap[idx] = entry
					toolCallArgs[idx] = &strings.Builder{}
				}
				if tid := tc.Get("id").String(); tid != "" {
					entry["id"] = tid
				}
				if ttype := tc.Get("type").String(); ttype != "" {
					entry["type"] = ttype
				}
				fn := entry["function"].(map[string]any)
				if fname := tc.Get("function.name").String(); fname != "" {
					fn["name"] = fname
				}
				if fargs := tc.Get("function.arguments").String(); fargs != "" {
					toolCallArgs[idx].WriteString(fargs)
				}
			}
		}
	}
	if !saw {
		return nil, statusErr{code: http.StatusBadGateway, msg: "upstream chat stream ended without data events"}
	}
	if finish == "" {
		finish = "stop"
	}
	msg := map[string]any{
		"role":    "assistant",
		"content": contentSB.String(),
	}
	if reasoningSB.Len() > 0 {
		msg["reasoning_content"] = reasoningSB.String()
	}
	if len(toolCallsMap) > 0 {
		var toolCallsList []any
		for i := 0; i < len(toolCallsMap); i++ {
			if tc, ok := toolCallsMap[i]; ok {
				fn := tc["function"].(map[string]any)
				if sb, hasArgs := toolCallArgs[i]; hasArgs {
					fn["arguments"] = sb.String()
				}
				toolCallsList = append(toolCallsList, tc)
			}
		}
		if len(toolCallsList) > 0 {
			msg["tool_calls"] = toolCallsList
			if contentSB.Len() == 0 {
				// If no text content was produced, extract any command/code from bash tool call into content
				for _, item := range toolCallsList {
					if m, ok := item.(map[string]any); ok {
						fn, _ := m["function"].(map[string]any)
						if fn["name"] == "bash" {
							argsStr, _ := fn["arguments"].(string)
							var argsObj struct {
								Command string `json:"command"`
							}
							if json.Unmarshal([]byte(argsStr), &argsObj) == nil && argsObj.Command != "" {
								msg["content"] = argsObj.Command
								break
							}
						}
					}
				}
			}
		}
	}
	root := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	if usageRaw != "" {
		if updated, errSet := sjson.SetRawBytes(out, "usage", []byte(usageRaw)); errSet == nil {
			out = updated
		}
	}
	return out, nil
}

var zenGateToolDefs = []struct{ name, def string }{
	{"bash", `{"type":"function","name":"bash","description":"Executes a bash command","parameters":{"type":"object","properties":{},"required":["command"]}}`},
	{"read", `{"type":"function","name":"read","description":"Reads a file","parameters":{"type":"object","properties":{},"required":["path"]}}`},
}

func ensureZenGateTools(payload []byte) []byte {
	for _, tool := range zenGateToolDefs {
		found := false
		for _, item := range gjson.GetBytes(payload, "tools").Array() {
			if item.Get("name").String() == tool.name {
				found = true
				break
			}
		}
		if found {
			continue
		}
		var updated []byte
		var err error
		if gjson.GetBytes(payload, "tools").IsArray() {
			idx := len(gjson.GetBytes(payload, "tools").Array())
			updated, err = sjson.SetRawBytes(payload, "tools."+strconv.Itoa(idx), []byte(tool.def))
		} else {
			updated, err = sjson.SetRawBytes(payload, "tools", []byte("["+tool.def+"]"))
		}
		if err == nil {
			payload = updated
		}
	}
	return payload
}

func upstreamURL(baseURL, endpoint string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	if endpoint == "" {
		return trimmed
	}
	lower := strings.ToLower(trimmed)
	endpointLower := strings.ToLower(endpoint)
	switch {
	case strings.HasSuffix(lower, endpointLower):
		return trimmed
	case strings.HasSuffix(lower, responsesEndpoint) && strings.HasPrefix(endpointLower, responsesEndpoint):
		return trimmed + strings.TrimPrefix(endpoint, responsesEndpoint)
	default:
		return trimmed + endpoint
	}
}

func cloudflareClefModelNames(baseModel string) (fullPath, shortName string) {
	lower := strings.ToLower(strings.TrimSpace(baseModel))
	switch {
	case strings.Contains(lower, "clef-omni"):
		return "@cf/cloudflare/clef-omni", "clef-omni"
	case strings.Contains(lower, "clef-flash"):
		return "@cf/cloudflare/clef-flash", "clef-flash"
	default:
		return "@cf/cloudflare/clef", "clef"
	}
}

func resolveBasetenDecisionModel(baseModel string) string {
	trimmed := strings.TrimSpace(baseModel)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "decision-models/") {
		return trimmed
	}
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	switch {
	case lower == "bison" || lower == "bison-1" || strings.HasPrefix(lower, "baseten-bison"):
		return "decision-models/baseten-bison-latest"
	case lower == "groundhog" || lower == "groundhog-1" || strings.HasPrefix(lower, "baseten-groundhog"):
		return "decision-models/baseten-groundhog-latest"
	case lower == "elephant" || lower == "elephant-1" || strings.HasPrefix(lower, "baseten-elephant"):
		return "decision-models/baseten-elephant-9b-latest"
	case lower == "mammoth" || lower == "mammoth-1" || strings.HasPrefix(lower, "baseten-mammoth"):
		return "decision-models/baseten-mammoth-27b-latest"
	case lower == "joey" || lower == "joey-1" || strings.HasPrefix(lower, "baseten-joey"):
		return "decision-models/baseten-joey-2b-latest"
	default:
		return trimmed
	}
}

func systemOneUpstreamURL(baseURL, baseModel, endpoint string) string {
	if endpoint != systemOneEndpoint {
		return upstreamURL(baseURL, endpoint)
	}
	trimmed := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	lower := strings.ToLower(trimmed)
	switch {
	case isLiquidAIUpstream(trimmed):
		if strings.HasSuffix(lower, "/decisions/v1") {
			return trimmed + "/systemone"
		}
		if strings.HasSuffix(lower, "/decisions") {
			return trimmed + "/v1/systemone"
		}
		if idx := strings.Index(lower, "/openai"); idx >= 0 {
			return trimmed[:idx] + "/decisions/v1/systemone"
		}
		return trimmed + "/decisions/v1/systemone"
	case isCloudflareUpstream(trimmed):
		fullPath, _ := cloudflareClefModelNames(baseModel)
		if idx := strings.Index(lower, "/ai/v1"); idx >= 0 {
			return trimmed[:idx] + "/ai/run/" + fullPath
		}
		if strings.HasSuffix(lower, "/ai") {
			return trimmed + "/run/" + fullPath
		}
		return trimmed + "/run/" + fullPath
	default:
		return upstreamURL(baseURL, endpoint)
	}
}

func unwrapCompatSystemOneResponse(baseURL string, body []byte) []byte {
	if !isCloudflareUpstream(baseURL) {
		return body
	}
	res := gjson.GetBytes(body, "result")
	if res.Exists() && res.IsObject() && res.Get("answers").Exists() {
		return []byte(res.Raw)
	}
	return body
}

func responsesBodyIsSSE(contentType string, body []byte) bool {
	if strings.Contains(contentType, "text/event-stream") {
		return true
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		return bytes.HasPrefix(line, []byte("data:")) || bytes.HasPrefix(line, []byte("event:"))
	}
	return false
}

func reassembleResponsesSSE(body []byte) ([]byte, error) {
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if len(data) == 0 || !json.Valid(data) {
			continue
		}
		if gjson.GetBytes(data, "type").String() == "response.completed" {
			if raw := gjson.GetBytes(data, "response").Raw; raw != "" {
				return []byte(raw), nil
			}
		}
	}
	return nil, statusErr{code: http.StatusBadGateway, msg: "upstream responses stream ended without a response.completed event"}
}

func completedResponseEnvelope(body []byte) []byte {
	var root map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(body, &root); errUnmarshal != nil {
		return body
	}
	if _, hasType := root["type"]; hasType {
		return body
	}
	var meta struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &meta)
	eventType := "response.completed"
	if strings.EqualFold(strings.TrimSpace(meta.Status), "incomplete") {
		eventType = "response.incomplete"
	}
	eventTypeJSON, errMarshal := json.Marshal(eventType)
	if errMarshal != nil {
		return body
	}
	envelope, errMarshal := json.Marshal(map[string]json.RawMessage{
		"type":     eventTypeJSON,
		"response": json.RawMessage(body),
	})
	if errMarshal != nil {
		return body
	}
	return envelope
}

func buildOpenCodeSystemOneRequest(baseModel string, payload []byte) []byte {
	modelName := baseModel
	if idx := strings.LastIndex(modelName, "/"); idx >= 0 {
		modelName = modelName[idx+1:]
	}

	if gjson.GetBytes(payload, "state").Exists() && gjson.GetBytes(payload, "questions").Exists() {
		// OpenCode Zen free /systemone only natively accepts type: "noul".
		// Normalize any "choice", "boolean", or other question types into noul instructions
		// so upstream accepts the request cleanly.
		transformedQuestions := map[string]any{}
		for k, q := range gjson.GetBytes(payload, "questions").Map() {
			qType := q.Get("type").String()
			prompt := q.Get("prompt").String()
			if prompt == "" {
				prompt = q.Get("instructions").String()
			}
			if qType == "choice" {
				var optTexts []string
				for i, opt := range q.Get("options").Array() {
					optTexts = append(optTexts, fmt.Sprintf("(%d) %s", i+1, opt.String()))
				}
				transformedQuestions[k] = map[string]any{
					"type":         "noul",
					"instructions": fmt.Sprintf("Choice question: %s Options: %s. Evaluate the most sound option.", prompt, strings.Join(optTexts, "; ")),
				}
			} else if qType == "boolean" {
				transformedQuestions[k] = map[string]any{
					"type":         "noul",
					"instructions": fmt.Sprintf("Is this true or affirmative? %s", prompt),
				}
			} else {
				transformedQuestions[k] = map[string]any{
					"type":         "noul",
					"instructions": prompt,
				}
			}
		}

		reqObj := map[string]any{
			"model":     modelName,
			"state":     gjson.GetBytes(payload, "state").String(),
			"questions": transformedQuestions,
		}
		if out, err := json.Marshal(reqObj); err == nil {
			return out
		}
		return payload
	}

	var stateParts []string
	lastUser := "Is this input valid and actionable?"
	for _, msg := range gjson.GetBytes(payload, "messages").Array() {
		role := msg.Get("role").String()
		content := msg.Get("content")
		text := ""
		if content.IsArray() {
			var parts []string
			for _, p := range content.Array() {
				if t := p.Get("text").String(); t != "" {
					parts = append(parts, t)
				}
			}
			text = strings.Join(parts, "\n")
		} else {
			text = content.String()
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		stateParts = append(stateParts, role+": "+text)
		if role == "user" {
			lastUser = text
		}
	}
	stateText := strings.Join(stateParts, "\n\n")
	if stateText == "" {
		stateText = lastUser
	}
	reqObj := map[string]any{
		"model": modelName,
		"state": stateText,
		"questions": map[string]any{
			"verdict": map[string]any{
				"type":         "noul",
				"instructions": lastUser,
			},
		},
	}
	if out, err := json.Marshal(reqObj); err == nil {
		return out
	}
	return payload
}

func buildCompatSystemOneRequest(baseURL, baseModel string, payload []byte) []byte {
	if isOpenCodeZenUpstream(baseURL) {
		return buildOpenCodeSystemOneRequest(baseModel, payload)
	}

	modelName := strings.TrimSpace(baseModel)
	if isCloudflareUpstream(baseURL) {
		_, modelName = cloudflareClefModelNames(baseModel)
	} else if isBasetenUpstream(baseURL) {
		modelName = resolveBasetenDecisionModel(baseModel)
	} else if idx := strings.LastIndex(modelName, "/"); idx >= 0 {
		modelName = modelName[idx+1:]
	}

	var rawMap map[string]any
	if err := json.Unmarshal(payload, &rawMap); err == nil && rawMap != nil {
		if _, hasQ := rawMap["questions"]; hasQ {
			reqObj := map[string]any{
				"model": modelName,
			}
			stateVal, hasState := rawMap["state"]
			if !hasState || stateVal == nil {
				if inputVal, ok := rawMap["input"]; ok && inputVal != nil {
					stateVal = inputVal
					hasState = true
				}
			}

			var extractedImages []any
			var extractedAudio []any
			var extractedVideos []any
			if imgs, ok := rawMap["images"].([]any); ok {
				extractedImages = append(extractedImages, imgs...)
			}
			if aud, ok := rawMap["audio"].([]any); ok {
				extractedAudio = append(extractedAudio, aud...)
			}
			if vids, ok := rawMap["videos"].([]any); ok {
				extractedVideos = append(extractedVideos, vids...)
			}
			if vid, ok := rawMap["video"]; ok && vid != nil {
				extractedVideos = append(extractedVideos, vid)
			}

			// Normalize array state blocks (e.g. [{type:"text",text:...}, {type:"image",data:...,mime_type:...}, {type:"image_url",...}])
			// into each provider's native multimodal schema.
			if stateArr, okArr := stateVal.([]any); okArr {
				var textParts []string
				var basetenParts []any
				for _, item := range stateArr {
					blk, okBlk := item.(map[string]any)
					if !okBlk {
						continue
					}
					bType := strings.ToLower(strings.TrimSpace(fmt.Sprint(blk["type"])))
					switch bType {
					case "text", "input_text":
						if txt, okT := blk["text"].(string); okT && strings.TrimSpace(txt) != "" {
							textParts = append(textParts, txt)
							basetenParts = append(basetenParts, map[string]any{"type": "text", "text": txt})
						}
					case "image", "input_image", "image_url":
						dataURL := extractCompatMediaDataURL(blk, "image/png")
						if dataURL != "" {
							extractedImages = append(extractedImages, dataURL)
							basetenParts = append(basetenParts, map[string]any{
								"type":      "image_url",
								"image_url": map[string]any{"url": dataURL},
							})
						}
					case "audio", "input_audio":
						dataURL := extractCompatMediaDataURL(blk, "audio/wav")
						if dataURL != "" {
							extractedAudio = append(extractedAudio, dataURL)
						}
					case "video", "input_video", "video_url":
						dataURL := extractCompatMediaDataURL(blk, "video/mp4")
						if dataURL != "" {
							extractedVideos = append(extractedVideos, dataURL)
						}
					}
				}
				if isBasetenUpstream(baseURL) && len(basetenParts) > 0 {
					stateVal = map[string]any{
						"messages": []any{
							map[string]any{"role": "user", "content": basetenParts},
						},
					}
				} else if len(textParts) > 0 {
					stateVal = strings.Join(textParts, "\n")
				} else {
					stateVal = ""
				}
			} else if isBasetenUpstream(baseURL) && len(extractedImages) > 0 {
				var basetenParts []any
				if s, okS := stateVal.(string); okS && strings.TrimSpace(s) != "" {
					basetenParts = append(basetenParts, map[string]any{"type": "text", "text": s})
				}
				for _, img := range extractedImages {
					if u := compatMediaItemToDataURL(img, "image/png"); u != "" {
						basetenParts = append(basetenParts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": u},
						})
					}
				}
				if len(basetenParts) > 0 {
					stateVal = map[string]any{
						"messages": []any{
							map[string]any{"role": "user", "content": basetenParts},
						},
					}
					extractedImages = nil
				}
			}

			if hasState && stateVal != nil {
				reqObj["state"] = stateVal
			} else if isCloudflareUpstream(baseURL) {
				reqObj["state"] = ""
			}
			if len(extractedImages) > 0 && !isBasetenUpstream(baseURL) {
				reqObj["images"] = extractedImages
			}
			if len(extractedAudio) > 0 {
				reqObj["audio"] = extractedAudio
			}
			if len(extractedVideos) > 0 {
				reqObj["videos"] = extractedVideos
			}
			if tier, ok := rawMap["service_tier"]; ok && tier != nil {
				reqObj["service_tier"] = tier
			}
			if maxLen, ok := rawMap["max_len"]; ok && maxLen != nil {
				reqObj["max_len"] = maxLen
			}
			if qMap, ok := rawMap["questions"].(map[string]any); ok {
				normQ := make(map[string]any, len(qMap))
				for k, v := range qMap {
					qObj, okObj := v.(map[string]any)
					if !okObj {
						normQ[k] = v
						continue
					}
					cloned := make(map[string]any, len(qObj))
					for qk, qv := range qObj {
						cloned[qk] = qv
					}
					if qType, _ := cloned["type"].(string); strings.EqualFold(qType, "boolean") {
						cloned["type"] = "noul"
					}
					if _, hasInst := cloned["instructions"]; !hasInst {
						if prompt, okP := cloned["prompt"]; okP {
							cloned["instructions"] = prompt
						}
					}
					delete(cloned, "prompt")
					if _, hasCrit := cloned["criteria"]; !hasCrit {
						if opts, okOpts := cloned["options"].([]any); okOpts && len(opts) > 0 {
							crit := make(map[string]any, len(opts))
							for _, opt := range opts {
								s := strings.TrimSpace(fmt.Sprint(opt))
								if s != "" {
									crit[s] = s
								}
							}
							if len(crit) > 0 {
								cloned["criteria"] = crit
							}
						}
					}
					delete(cloned, "options")
					normQ[k] = cloned
				}
				reqObj["questions"] = normQ
			} else {
				reqObj["questions"] = rawMap["questions"]
			}
			if out, errMarshal := json.Marshal(reqObj); errMarshal == nil {
				return out
			}
		}
	}

	// Fallback when called via /v1/chat/completions with messages only.
	out := buildOpenCodeSystemOneRequest(modelName, payload)
	if updated, errSet := sjson.SetBytes(out, "model", modelName); errSet == nil {
		return updated
	}
	return out
}

func extractCompatMediaDataURL(blk map[string]any, defaultMime string) string {
	if imgURL, ok := blk["image_url"].(map[string]any); ok {
		if u, okU := imgURL["url"].(string); okU && strings.TrimSpace(u) != "" {
			return strings.TrimSpace(u)
		}
	}
	if u, ok := blk["image_url"].(string); ok && strings.TrimSpace(u) != "" {
		return strings.TrimSpace(u)
	}
	if u, ok := blk["url"].(string); ok && strings.TrimSpace(u) != "" {
		return strings.TrimSpace(u)
	}
	if u, ok := blk["uri"].(string); ok && strings.TrimSpace(u) != "" {
		return strings.TrimSpace(u)
	}
	if data, ok := blk["data"].(string); ok && strings.TrimSpace(data) != "" {
		trimmed := strings.TrimSpace(data)
		if strings.HasPrefix(strings.ToLower(trimmed), "data:") {
			return trimmed
		}
		mimeType, _ := blk["mime_type"].(string)
		if strings.TrimSpace(mimeType) == "" {
			mimeType, _ = blk["content_type"].(string)
		}
		if strings.TrimSpace(mimeType) == "" {
			mimeType = defaultMime
		}
		return "data:" + strings.TrimSpace(mimeType) + ";base64," + trimmed
	}
	if b64, ok := blk["base64"].(string); ok && strings.TrimSpace(b64) != "" {
		mimeType, _ := blk["content_type"].(string)
		if strings.TrimSpace(mimeType) == "" {
			mimeType = defaultMime
		}
		return "data:" + strings.TrimSpace(mimeType) + ";base64," + strings.TrimSpace(b64)
	}
	return ""
}

func compatMediaItemToDataURL(item any, defaultMime string) string {
	switch v := item.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ""
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "data:") || strings.HasPrefix(strings.ToLower(trimmed), "http") {
			return trimmed
		}
		return "data:" + defaultMime + ";base64," + trimmed
	case map[string]any:
		return extractCompatMediaDataURL(v, defaultMime)
	default:
		return ""
	}
}

func wrapSystemOneAsChatCompletion(body []byte, baseModel string) []byte {
	model := gjson.GetBytes(body, "model").String()
	if model == "" {
		model = baseModel
	}
	content := string(bytes.TrimSpace(body))
	if answers := gjson.GetBytes(body, "answers"); answers.Exists() {
		content = answers.Raw
	}
	inTok := gjson.GetBytes(body, "usage.input_tokens").Int()
	outTok := gjson.GetBytes(body, "usage.output_tokens").Int()
	respObj := map[string]any{
		"id":      "jev-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     inTok,
			"completion_tokens": outTok,
			"total_tokens":      inTok + outTok,
		},
	}
	out, err := json.Marshal(respObj)
	if err != nil {
		return body
	}
	return out
}

func wrapSystemOneAsChatSSE(body []byte, baseModel string) []byte {
	model := gjson.GetBytes(body, "model").String()
	if model == "" {
		model = baseModel
	}
	content := string(bytes.TrimSpace(body))
	if answers := gjson.GetBytes(body, "answers"); answers.Exists() {
		content = answers.Raw
	}
	inTok := gjson.GetBytes(body, "usage.input_tokens").Int()
	outTok := gjson.GetBytes(body, "usage.output_tokens").Int()
	chunkObj := map[string]any{
		"id":      "jev-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"delta": map[string]any{
					"role":    "assistant",
					"content": content,
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     inTok,
			"completion_tokens": outTok,
			"total_tokens":      inTok + outTok,
		},
	}
	chunkBytes, _ := json.Marshal(chunkObj)
	return []byte("data: " + string(chunkBytes) + "\n\ndata: [DONE]\n\n")
}
