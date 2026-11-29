package auth

import (
	"bytes"
	"context"
	"fmt"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/tidwall/gjson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func discardStreamChunks(ch <-chan cliproxyexecutor.StreamChunk) {
	if ch == nil {
		return
	}
	go func() {
		for range ch {
		}
	}()
}

type streamBootstrapError struct {
	cause   error
	headers http.Header
	// attemptID identifies the upstream attempt marker this wrapper was
	// built from, so syncPreferredUpstreamError can tell a retry hint
	// refreshed for the same attempt apart from one raised by a different
	// credential attempt that surfaced an equal error value.
	attemptID uint64
}

func cloneHTTPHeader(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	return headers.Clone()
}

func newStreamBootstrapError(err error, headers http.Header) error {
	if err == nil {
		return nil
	}
	upstreamAttempt := hasUpstreamExecutionAttempt(err)
	provider := upstreamAttemptProviderFromError(err)
	var marked *upstreamExecutionAttemptError
	attemptID := uint64(0)
	if errors.As(err, &marked) && marked != nil {
		attemptID = marked.attemptID
	}
	err = unwrapUpstreamExecutionAttempt(err)
	if existing, ok := err.(*streamBootstrapError); ok && existing != nil {
		// Already wrapped: refresh the captured headers when the caller
		// supplies a newer set, but never nest another wrapper.
		if headers != nil {
			existing.headers = cloneHTTPHeader(headers)
		}
		if upstreamAttempt {
			return markUpstreamExecutionAttemptWithProviderAndID(existing, provider, attemptID)
		}
		return existing
	}
	bootstrapErr := &streamBootstrapError{
		cause:     err,
		headers:   cloneHTTPHeader(headers),
		attemptID: attemptID,
	}
	if upstreamAttempt {
		return markUpstreamExecutionAttemptWithProviderAndID(bootstrapErr, provider, attemptID)
	}
	return bootstrapErr
}

func (m *Manager) firstTokenTimeoutDuration(provider string) time.Duration {
	if m == nil {
		return 0
	}
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil {
		return 0
	}
	// Provider-specific override takes precedence
	if pCfg, ok := cfg.Routing.Providers[strings.ToLower(strings.TrimSpace(provider))]; ok {
		if raw := strings.TrimSpace(pCfg.FirstTokenTimeout); raw != "" {
			if d, err := time.ParseDuration(raw); err == nil && d > 0 {
				return d
			}
		}
	}
	// Global routing fallback
	if raw := strings.TrimSpace(cfg.Routing.FirstTokenTimeout); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 0
}

const (
	// firstTokenPer1kPromptTokens widens the first-token ceiling for large prompts.
	// Long-context reasoning legitimately needs well over the base budget before the
	// first chunk arrives; failing such a request over burns a healthy credential and
	// still returns nothing.
	firstTokenPer1kPromptTokens = 100 * time.Millisecond
	// firstTokenMaxExtraBudget caps the widening so a huge prompt cannot hide a
	// genuinely dead credential indefinitely.
	firstTokenMaxExtraBudget = 120 * time.Second
	// estimatedBytesPerToken is a conservative (overestimating) text ratio.
	estimatedBytesPerToken = 3
	// defaultStreamIdleTimeout aborts a stream that stops producing chunks mid-flight.
	// It is deliberately generous: only a true hang should be cut, never a slow model.
	defaultStreamIdleTimeout = 180 * time.Second
)

// effectiveFirstTokenTimeout scales the configured base ceiling with the reasoning
// level of the requested model and with prompt size.
//
// Scaling only ever raises the ceiling: the result is never below the configured base,
// so it cannot introduce failovers that the base value would not already produce.
// Reasoning models and long prompts legitimately need more time before the first
// chunk; cutting them off would burn a healthy credential and still return nothing.
func (m *Manager) effectiveFirstTokenTimeout(provider, model string, payload []byte) time.Duration {
	base := m.firstTokenTimeoutDuration(provider)
	if base <= 0 {
		return 0
	}
	scaled := time.Duration(float64(base) * firstTokenReasoningMultiplier(model, payload))
	extra := time.Duration(estimatePromptTokens(payload)/1000) * firstTokenPer1kPromptTokens
	if extra > firstTokenMaxExtraBudget {
		extra = firstTokenMaxExtraBudget
	}
	return scaled + extra
}

// firstTokenReasoningMultiplier widens the deadline for models that think before they
// answer. Detection is deliberately conservative: an unrecognised model keeps the base
// budget, and every recognised level only adds time.
func firstTokenReasoningMultiplier(model string, payload []byte) float64 {
	name := strings.ToLower(strings.TrimSpace(model))
	for _, token := range []string{"-max", "-xhigh", "-high", "-thinking", "-tiered", "-pro"} {
		if strings.Contains(name, token) {
			return 1.5
		}
	}
	effort := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "reasoning_effort").String()))
	if effort == "" {
		effort = strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "reasoning.effort").String()))
	}
	switch effort {
	case "high", "xhigh", "max":
		return 1.5
	case "medium":
		return 1.25
	}
	if strings.Contains(name, "-medium") {
		return 1.25
	}
	return 1
}

// estimatePromptTokens returns a deliberately generous token estimate for a request body.
// Overestimating only widens the deadline; underestimating would reintroduce false
// first-token failovers, so text parts are counted with a low bytes-per-token ratio.
func estimatePromptTokens(payload []byte) int {
	if len(payload) == 0 {
		return 0
	}
	var chars int64
	addText := func(v gjson.Result) {
		if v.Type == gjson.String {
			chars += int64(len(v.Str))
		}
	}
	for _, key := range []string{"messages", "input", "contents"} {
		root := gjson.GetBytes(payload, key)
		if !root.IsArray() {
			continue
		}
		root.ForEach(func(_, item gjson.Result) bool {
			if !item.IsObject() {
				return true
			}
			item.ForEach(func(field, value gjson.Result) bool {
				switch field.Str {
				case "content", "parts", "text":
					if value.IsArray() {
						value.ForEach(func(_, part gjson.Result) bool {
							if part.IsObject() {
								addText(part.Get("text"))
							} else {
								addText(part)
							}
							return true
						})
						return true
					}
					addText(value)
				}
				return true
			})
			return true
		})
	}
	addText(gjson.GetBytes(payload, "system"))
	addText(gjson.GetBytes(payload, "instructions"))
	chars += int64(len(gjson.GetBytes(payload, "tools").Raw))
	return int(chars / estimatedBytesPerToken)
}

// streamIdleTimeout resolves the post-first-chunk silence ceiling. An explicit "0s"
// disables the watchdog; an unparsable value falls back to the default instead of
// silently disabling protection.
func (m *Manager) streamIdleTimeout() time.Duration {
	if m == nil {
		return defaultStreamIdleTimeout
	}
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil {
		return defaultStreamIdleTimeout
	}
	raw := strings.TrimSpace(cfg.Routing.StreamIdleTimeout)
	if raw == "" {
		return defaultStreamIdleTimeout
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return defaultStreamIdleTimeout
	}
	if parsed <= 0 {
		return 0
	}
	return parsed
}

// hasFailoverCandidate reports whether a stalled attempt on auth can be replaced
// by another usable credential for the same route model.
//
// The first-token timeout is only a failover trigger. When it fires and no
// alternative credential exists, cancelling the attempt would convert a slow but
// valid upstream response into a hard 504, so callers must skip enforcement in
// that case and let the upstream finish.
func (m *Manager) hasFailoverCandidate(auth *Auth, provider, routeModel string) bool {
	if m == nil || auth == nil {
		return false
	}
	providerKey := executorKeyFromAuth(auth)
	if providerKey == "" {
		providerKey = canonicalSchedulingProvider(provider)
	}
	m.mu.RLock()
	candidates := make([]*Auth, 0, len(m.auths))
	for _, candidate := range m.auths {
		if candidate == nil || candidate.Disabled || candidate.ID == auth.ID {
			continue
		}
		if executorKeyFromAuth(candidate) != providerKey {
			continue
		}
		candidates = append(candidates, candidate)
	}
	m.mu.RUnlock()
	if len(candidates) == 0 {
		return false
	}
	registryRef := registry.GetGlobalRegistry()
	now := time.Now()
	for _, candidate := range candidates {
		if routeModel != "" && !m.authSupportsRouteModel(registryRef, candidate, routeModel) {
			continue
		}
		checkModel := m.selectionModelForAuth(candidate, routeModel)
		if blocked, _, _ := isAuthBlockedForModel(candidate, checkModel, now); blocked {
			continue
		}
		return true
	}
	return false
}

func (e *streamBootstrapError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *streamBootstrapError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *streamBootstrapError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return cloneHTTPHeader(e.headers)
}

// streamHeaderError attaches upstream response headers to an error that must be
// returned directly (for example a request-fault bootstrap failure) without
// becoming a streamBootstrapError. It exposes Headers() so the error path can
// forward upstream diagnostic headers, while Unwrap preserves the original
// error classification and status.
type streamHeaderError struct {
	cause   error
	headers http.Header
}

func (e *streamHeaderError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *streamHeaderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *streamHeaderError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return cloneHTTPHeader(e.headers)
}

func newStreamHeaderError(err error, headers http.Header) error {
	if err == nil {
		return nil
	}
	if headers == nil {
		return err
	}
	if existing, ok := err.(*streamHeaderError); ok && existing != nil {
		return &streamHeaderError{cause: existing.cause, headers: cloneHTTPHeader(headers)}
	}
	return &streamHeaderError{cause: err, headers: cloneHTTPHeader(headers)}
}

func streamErrorResult(headers http.Header, err error) *cliproxyexecutor.StreamResult {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Err: err}
	close(ch)
	return &cliproxyexecutor.StreamResult{
		Headers: cloneHTTPHeader(headers),
		Chunks:  ch,
	}
}

func validateStreamResult(result *cliproxyexecutor.StreamResult, err error) (*cliproxyexecutor.StreamResult, error) {
	if err != nil {
		return result, err
	}
	if result == nil || result.Chunks == nil {
		return result, &Error{Code: "empty_stream", Message: "upstream stream has no source", Retryable: true}
	}
	return result, nil
}

func readStreamBootstrap(ctx context.Context, ch <-chan cliproxyexecutor.StreamChunk) ([]cliproxyexecutor.StreamChunk, bool, error) {
	if ch == nil {
		return nil, true, nil
	}
	sawIncomplete := false
	for {
		var (
			chunk cliproxyexecutor.StreamChunk
			ok    bool
		)
		if ctx != nil {
			// Prefer a chunk that is already available so an upstream error delivered together
			// with a context cancellation is not discarded.
			select {
			case chunk, ok = <-ch:
			default:
				select {
				case <-ctx.Done():
					return nil, false, ctx.Err()
				case chunk, ok = <-ch:
				}
			}
		} else {
			chunk, ok = <-ch
		}
		if !ok {
			return nil, true, nil
		}
		if chunk.Err != nil {
			return nil, false, chunk.Err
		}
		if len(chunk.Payload) == 0 {
			if chunk.Incomplete {
				sawIncomplete = true
			}
			continue
		}
		if sawIncomplete {
			chunk.Incomplete = true
		}
		return []cliproxyexecutor.StreamChunk{chunk}, false, nil
	}
}

// recordCanceledUpstreamCooldown keeps an upstream-confirmed cooldown (an error carrying
// RetryAfter) when the request context was canceled while the executor was returning, for
// example because the downstream connection was closed in response to the same upstream error.
// Errors without RetryAfter, such as plain client cancellations, are not recorded.
func (m *Manager) recordCanceledUpstreamCooldown(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, opts cliproxyexecutor.Options, err error, ephemeral bool, executionSeq uint64) {
	retryAfter := retryAfterFromError(err)
	if m == nil || auth == nil || retryAfter == nil {
		return
	}
	action, okAction := matchRequestScopedErrorAction(auth, err, m.requestScopedErrorConfig(ctx))
	result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(err), Options: opts, RetryAfter: retryAfter, AccessToken: authAccessTokenForRequest(ctx, auth, opts.Headers), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
	result.CredentialScope = isCredentialScopedError(err)
	applyRequestScopedActionToResult(action, okAction, &result)
	m.recordExecutionResult(context.WithoutCancel(ctx), result, auth, ephemeral)
}

func (m *Manager) wrapStreamResult(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64) *cliproxyexecutor.StreamResult {
	return m.wrapStreamResultWithCancel(ctx, auth, provider, resultModel, routeModel, headers, buffered, remaining, aliasResult, ephemeralResult, opts, executionSeq, nil)
}

func (m *Manager) wrapStreamResultWithCancel(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64, cancelAttempt context.CancelFunc) *cliproxyexecutor.StreamResult {
	ctx = WithCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts) || IsCodexClientRequest(ctx, opts.Headers))
	accessToken := authAccessTokenForRequest(ctx, auth, opts.Headers)
	out := make(chan cliproxyexecutor.StreamChunk)
	streamStart := time.Now()
	go func() {
		defer close(out)
		if cancelAttempt != nil {
			defer cancelAttempt()
		}
		var failed bool
		var sawCompleted bool
		var sawIncomplete bool
		forward := true
		var rewriter *StreamRewriter
		if aliasResult.ForceMapping && strings.TrimSpace(aliasResult.OriginalAlias) != "" {
			rewriter = NewStreamRewriter(StreamRewriteOptions{RewriteModel: aliasResult.OriginalAlias})
		}
		emit := func(chunk cliproxyexecutor.StreamChunk) bool {
			if chunk.Err != nil && !failed {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if retryAfterFromError(chunk.Err) != nil {
						m.recordCanceledUpstreamCooldown(ctx, auth, provider, resultModel, routeModel, opts, chunk.Err, ephemeralResult, executionSeq)
						failed = true
						return false
					}
					if !isRequestScopedError(chunk.Err) {
						failed = true
						return false
					}
				}
				failed = true
				entry := logEntryWithRequestID(ctx)
				warnLogUpstreamFailure(ctx, entry, provider, resultModel, auth, time.Since(streamStart), chunk.Err)
				rerr := resultErrorFromError(chunk.Err)
				action, okAction := matchRequestScopedErrorAction(auth, chunk.Err, m.requestScopedErrorConfig(ctx))
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: opts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(chunk.Err)
				result.CredentialScope = isCredentialScopedError(chunk.Err)
				applyRequestScopedActionToResult(action, okAction, &result)
				m.recordExecutionResult(ctx, result, auth, ephemeralResult)
				if okAction && !isRequestTerminatedError(chunk.Err) && !isRequestStopError(chunk.Err) && !isTOSViolationError(chunk.Err) {
					if isRequestScopedStop(action, okAction) {
						chunk.Err = wrapRequestStopError(chunk.Err)
					} else {
						chunk.Err = wrapRequestScopedContinueError(chunk.Err)
					}
				}
			}
			if !forward {
				return false
			}
			if chunk.Err != nil {
				if session := continuitySessionFromContext(ctx); session != nil {
					session.setLastStreamProvider(provider)
				}
				if ctx == nil {
					out <- chunk
					if cancelAttempt != nil {
						cancelAttempt()
					}
					forward = false
					return true
				}
				select {
				case <-ctx.Done():
					forward = false
					return false
				case out <- chunk:
					if cancelAttempt != nil {
						cancelAttempt()
					}
					forward = false
					return true
				}
			}
			if chunk.Incomplete {
				sawIncomplete = true
			}
			if len(chunk.Payload) == 0 {
				return true
			}
			completedChunk, incompleteChunk := streamPayloadCompletionFlags(chunk.Payload)
			if completedChunk {
				sawCompleted = true
			}
			if incompleteChunk {
				sawIncomplete = true
			}
			payload := rewriteForceMappedStreamChunk(rewriter, chunk.Payload)
			if len(payload) == 0 {
				return true
			}
			chunk.Payload = payload
			if ctx == nil {
				out <- chunk
				return true
			}
			select {
			case <-ctx.Done():
				forward = false
				return false
			case out <- chunk:
				return true
			}
		}
		for _, chunk := range buffered {
			if !forward {
				break
			}
			if ok := emit(chunk); !ok {
				if cancelAttempt != nil {
					cancelAttempt()
				}
				discardStreamChunks(remaining)
				return
			}
		}
		idle := m.streamIdleTimeout()
		var idleTimer *time.Timer
		var idleCh <-chan time.Time
		if idle > 0 {
			idleTimer = time.NewTimer(idle)
			defer idleTimer.Stop()
			idleCh = idleTimer.C
		}
		for {
			var (
				chunk cliproxyexecutor.StreamChunk
				open  bool
			)
			if ctx != nil {
				// Prefer a chunk that is already available so an upstream error delivered
				// together with cancellation can still record its RetryAfter cooldown.
				select {
				case chunk, open = <-remaining:
				default:
					select {
					case <-ctx.Done():
						if cancelAttempt != nil {
							cancelAttempt()
						}
						discardStreamChunks(remaining)
						return
					case <-idleCh:
						if cancelAttempt != nil {
							cancelAttempt()
						}
						if forward {
							emit(cliproxyexecutor.StreamChunk{Err: &Error{
								Code:       ErrorCodeStreamIdleTimeout,
								Message:    fmt.Sprintf("stream idle timeout: no upstream data for %s", idle),
								HTTPStatus: http.StatusGatewayTimeout,
							}})
						}
						discardStreamChunks(remaining)
						return
					case chunk, open = <-remaining:
					}
				}
			} else {
				select {
				case <-idleCh:
					if cancelAttempt != nil {
						cancelAttempt()
					}
					if forward {
						emit(cliproxyexecutor.StreamChunk{Err: &Error{
							Code:       ErrorCodeStreamIdleTimeout,
							Message:    fmt.Sprintf("stream idle timeout: no upstream data for %s", idle),
							HTTPStatus: http.StatusGatewayTimeout,
						}})
					}
					discardStreamChunks(remaining)
					return
				case chunk, open = <-remaining:
				}
			}
			if !open {
				break
			}
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idle)
			}
			if !forward {
				continue
			}
			if ok := emit(chunk); !ok {
				if cancelAttempt != nil {
					cancelAttempt()
				}
				discardStreamChunks(remaining)
				return
			}
		}
		if forward {
			tail := finishForceMappedStreamChunks(rewriter)
			rewriter = nil
			if len(tail) > 0 {
				tailChunk := cliproxyexecutor.StreamChunk{Payload: tail}
				if !emit(tailChunk) {
					return
				}
			}
		}
		if !failed && (ctx == nil || ctx.Err() == nil) {
			m.recordExecutionResult(ctx, Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: true, CompletedResponse: sawCompleted && !sawIncomplete, Options: opts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}, auth, ephemeralResult)
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}
}

// drainRemaining forwards upstream chunks until the channel closes, aborting a
// stream that stays silent longer than idle.
//
// A silent upstream would otherwise leave the client waiting until its own
// timeout while the credential keeps a live connection. The abort is surfaced as
// a stream error and never retried, because payload bytes already reached the
// downstream. It returns false when the downstream disappeared, which tells the
// caller to stop forwarding.
func drainRemaining(remaining <-chan cliproxyexecutor.StreamChunk, idle time.Duration, abort func(), emit func(cliproxyexecutor.StreamChunk) bool) bool {
	if idle <= 0 {
		for chunk := range remaining {
			if !emit(chunk) {
				return false
			}
		}
		return true
	}
	timer := time.NewTimer(idle)
	defer timer.Stop()
	for {
		select {
		case chunk, ok := <-remaining:
			if !ok {
				return true
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(idle)
			if !emit(chunk) {
				return false
			}
		case <-timer.C:
			if abort != nil {
				abort()
			}
			emit(cliproxyexecutor.StreamChunk{Err: &Error{
				Code:       ErrorCodeStreamIdleTimeout,
				Message:    fmt.Sprintf("stream idle timeout: no upstream data for %s", idle),
				HTTPStatus: http.StatusGatewayTimeout,
			}})
			return false
		}
	}
}

func streamPayloadCompletionFlags(payload []byte) (completed, incomplete bool) {
	if len(payload) == 0 {
		return false, false
	}
	for _, rawLine := range bytes.Split(payload, []byte("\n")) {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 || bytes.HasPrefix(line, []byte(":")) || bytes.HasPrefix(line, []byte("event:")) || bytes.HasPrefix(line, []byte("id:")) || bytes.HasPrefix(line, []byte("retry:")) {
			continue
		}
		data := line
		if bytes.HasPrefix(line, []byte("data:")) {
			data = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' {
			continue
		}
		comp, incomp := jsonObjectCompletionFlags(data)
		if comp {
			completed = true
		}
		if incomp {
			incomplete = true
		}
	}
	return completed, incomplete
}

// anthropicStopReasonFlags classifies an Anthropic stop_reason value with the
// same allow/deny semantics for both streaming message_delta events and
// non-streaming message payloads.
func anthropicStopReasonFlags(stopReason string) (completed, incomplete bool) {
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "max_tokens", "stopsequencemaxtokens", "refusal", "model_context_window_exceeded", "pause_turn":
		return false, true
	case "end_turn", "stop_sequence", "tool_use":
		return true, false
	}
	return false, false
}

// geminiCandidatesCompletionFlags inspects a Gemini/Antigravity candidates slice
// and classifies terminal finishReason values as completed or incomplete.
func geminiCandidatesCompletionFlags(candidates []any) (completed, incomplete bool) {
	for _, item := range candidates {
		cand, okCand := item.(map[string]any)
		if !okCand {
			continue
		}
		fr, okFR := cand["finishReason"].(string)
		if !okFR {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(fr)) {
		case "MAX_TOKENS",
			"SAFETY",
			"RECITATION",
			"OTHER",
			"MALFORMED_FUNCTION_CALL",
			"UNEXPECTED_TOOL_CALL",
			"MALFORMED_RESPONSE",
			"PROHIBITED_CONTENT",
			"BLOCKLIST",
			"SPII",
			"IMAGE_SAFETY",
			"LANGUAGE",
			"NO_IMAGE":
			incomplete = true
		case "STOP":
			completed = true
		}
	}
	return completed, incomplete
}

func isInteractionsIncompleteFinishReason(finishReason string) bool {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length", "max_tokens", "max_output_tokens", "content_filter", "safety", "recitation":
		return true
	}
	return false
}

func jsonObjectCompletionFlags(rawJSON []byte) (completed, incomplete bool) {
	return jsonObjectCompletionFlagsWithInteractions(rawJSON, true)
}

func jsonObjectCompletionFlagsWithInteractions(rawJSON []byte, includeInteractionsSSE bool) (completed, incomplete bool) {
	var obj map[string]any
	if err := json.Unmarshal(rawJSON, &obj); err != nil || len(obj) == 0 {
		return false, false
	}
	if obj["error"] != nil {
		return false, true
	}
	eventType, _ := obj["type"].(string)
	eventType = strings.TrimSpace(eventType)
	usedEventTypeField := false
	if includeInteractionsSSE && eventType == "" {
		if interactionEventType, ok := obj["event_type"].(string); ok {
			eventType = strings.TrimSpace(interactionEventType)
			usedEventTypeField = eventType != ""
		}
	}
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	respObj, hasRespObj := obj["response"].(map[string]any)
	if hasRespObj {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			incomplete = true
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	isInteraction := false
	if includeInteractionsSSE {
		if obj["incomplete_details"] != nil {
			incomplete = true
		}
		objectType, _ := obj["object"].(string)
		objectType = strings.ToLower(strings.TrimSpace(objectType))
		interactionObj, hasInteractionObj := obj["interaction"].(map[string]any)
		isInteraction = hasInteractionObj || objectType == "interaction"
		if hasInteractionObj {
			if interactionObj["error"] != nil || interactionObj["incomplete_details"] != nil {
				incomplete = true
			}
			if interactionStatus, _ := interactionObj["status"].(string); strings.TrimSpace(interactionStatus) != "" {
				status = strings.ToLower(strings.TrimSpace(interactionStatus))
			}
			if fr, okFR := interactionObj["finish_reason"].(string); okFR && isInteractionsIncompleteFinishReason(fr) {
				incomplete = true
			}
		}
		if isInteraction || strings.HasPrefix(eventType, "interaction.") || (usedEventTypeField && eventType == "finish") {
			if fr, okFR := obj["finish_reason"].(string); okFR && isInteractionsIncompleteFinishReason(fr) {
				incomplete = true
			}
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled":
		return false, true
	case "completed", "requires_action":
		if isInteraction {
			completed = true
		}
	}
	switch eventType {
	case "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error":
		return false, true
	case "interaction.incomplete", "interaction.failed", "interaction.cancelled", "interaction.canceled":
		if includeInteractionsSSE {
			return false, true
		}
	case "response.completed", "response.done", "message_stop":
		if status == "" || status == "completed" {
			return true, incomplete
		}
		return false, true
	case "interaction.completed", "interaction.complete", "interaction.done":
		if includeInteractionsSSE {
			if status == "" || status == "completed" || status == "requires_action" {
				return true, incomplete
			}
			return false, true
		}
	case "finish":
		if includeInteractionsSSE && usedEventTypeField {
			if status == "" || status == "completed" || status == "requires_action" {
				return true, incomplete
			}
			return false, true
		}
	case "message_delta":
		if deltaObj, ok := obj["delta"].(map[string]any); ok {
			if sr, okSR := deltaObj["stop_reason"].(string); okSR {
				deltaCompleted, deltaIncomplete := anthropicStopReasonFlags(sr)
				if deltaIncomplete {
					incomplete = true
				}
				if deltaCompleted {
					completed = true
				}
			}
		}
	}
	if choices, ok := obj["choices"].([]any); ok {
		for _, item := range choices {
			choice, okChoice := item.(map[string]any)
			if !okChoice {
				continue
			}
			fr, okFR := choice["finish_reason"].(string)
			if !okFR {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(fr)) {
			case "length", "content_filter":
				incomplete = true
			case "stop", "tool_calls", "function_call", "end_turn":
				completed = true
			}
		}
	}
	if candidates, ok := obj["candidates"].([]any); ok {
		candCompleted, candIncomplete := geminiCandidatesCompletionFlags(candidates)
		if candCompleted {
			completed = true
		}
		if candIncomplete {
			incomplete = true
		}
	}
	if hasRespObj {
		if candidates, ok := respObj["candidates"].([]any); ok {
			candCompleted, candIncomplete := geminiCandidatesCompletionFlags(candidates)
			if candCompleted {
				completed = true
			}
			if candIncomplete {
				incomplete = true
			}
		}
	}
	return completed, incomplete
}

func isCompletedExecutionPayload(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return false
	}
	if obj["error"] != nil || obj["incomplete_details"] != nil {
		return false
	}
	comp, incomp := jsonObjectCompletionFlagsWithInteractions(trimmed, false)
	if incomp {
		return false
	}
	if comp {
		return true
	}
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	if respObj, ok := obj["response"].(map[string]any); ok {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			return false
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled", "in_progress", "queued":
		return false
	case "completed":
		return true
	}
	if objType, _ := obj["type"].(string); strings.TrimSpace(objType) == "message" {
		if stopReason, ok := obj["stop_reason"].(string); ok {
			msgCompleted, msgIncomplete := anthropicStopReasonFlags(stopReason)
			if msgIncomplete {
				return false
			}
			if msgCompleted {
				return true
			}
		}
	}
	if output, ok := obj["output"].([]any); ok && len(output) > 0 && status == "" {
		return true
	}
	return false
}

func (m *Manager) executeStreamWithModelPool(ctx context.Context, executor ProviderExecutor, auth *Auth, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, routeModel, executionModel string, execModels []string, pooled bool, aliasResult OAuthModelAliasResult, routing *apiKeyModelRoutingSnapshot, allowRetry bool, ephemeralResult bool) (*cliproxyexecutor.StreamResult, error) {
	if executor == nil {
		return nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	executor = executorForAuth(executor, auth)
	baseCtx := contextWithRequestedModelAlias(ctx, opts, routeModel)
	var lastErr error
	var upstreamErr error
	didRefreshOnUnauthorized := false
	for idx, execModel := range execModels {
		execCtx := withUpstreamAttemptProvider(m.newUpstreamAttemptContext(baseCtx), provider)
		resultModel := m.stateModelForExecution(auth, routeModel, execModel, pooled)
		execReq := req
		execReq.Model = execModel
		if executionModel != "" {
			execReq.Model = executionModel
		}
		execOpts := opts
		payload := execOpts.OriginalRequest
		if len(payload) == 0 {
			payload = execReq.Payload
		}
		execOpts.Metadata = ensureCanonicalSessionMetadata(execOpts.Metadata, execOpts.Headers, payload)
		var errIntercept error
		execReq, execOpts, errIntercept = prepareRequestAfterAuth(execCtx, executor, auth, provider, execReq, execOpts, requestedModelAliasFromOptions(execOpts, routeModel))
		if errIntercept != nil {
			if isCredentialTerminatedError(errIntercept) {
				if auth != nil {
					recordRequestRefusedAuth(execCtx, auth.ID)
				}
				if upstreamErr != nil {
					return nil, preferredExecutionAttemptError(lastErr, upstreamErr)
				}
			}
			return nil, errIntercept
		}
		execReq = attachResolvedExecutionModelInfo(routing, execReq, auth, routeModel, execModel, executionModel != "")
		if errCtx := execCtx.Err(); errCtx != nil {
			return nil, errCtx
		}
		entry := logEntryWithRequestID(execCtx)
		execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
		executionSeq := m.nextExecutionSeq()
		var timedOut atomic.Bool
		var timer *time.Timer
		failoverAvailable := m.hasFailoverCandidate(auth, provider, routeModel)
		firstTokenDeadline := m.effectiveFirstTokenTimeout(provider, routeModel, payload)
		accessToken := authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
		var activeAuth atomic.Pointer[Auth]
		activeAuth.Store(auth)
		syncActiveAuth := func() {
			if currentAuth := activeAuth.Load(); currentAuth != nil && currentAuth != auth {
				auth = currentAuth
				accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
			}
		}

		var cancelAttempt context.CancelFunc
		var attemptCleaned bool
		startAttempt := func(parent context.Context) context.Context {
			if cancelAttempt != nil {
				cancelAttempt()
			}
			var attemptCtx context.Context
			attemptCtx, cancelAttempt = context.WithCancel(parent)
			attemptCtx = m.withExecutionAuthRefresh(attemptCtx, executionAuthRefreshOptions{
				ephemeral: ephemeralResult,
				onAuthUpdated: func(updated *Auth) {
					if updated != nil {
						activeAuth.Store(updated.Clone())
					}
				},
			})
			attemptCleaned = false
			return attemptCtx
		}
		cancelCurrentAttempt := func() {
			if cancelAttempt != nil {
				cancelAttempt()
				cancelAttempt = nil
			}
		}
		abandonAttempt := func(res *cliproxyexecutor.StreamResult) {
			cancelCurrentAttempt()
			if attemptCleaned {
				return
			}
			attemptCleaned = true
			if res != nil && res.Chunks != nil {
				discardStreamChunks(res.Chunks)
			}
		}

		var preRefreshStreamErr error
		activeAuth.Store(auth)
		attemptCtx := startAttempt(execCtx)
		if firstTokenDeadline > 0 && failoverAvailable && execCtx != nil {
			timer = time.AfterFunc(firstTokenDeadline, func() {
				timedOut.Store(true)
				cancelCurrentAttempt()
			})
		}
		startStream := time.Now()
		streamResult, errStream := executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
		syncActiveAuth()
		errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
		durationStream := time.Since(startStream)
		if errStream != nil && timedOut.Load() && (execCtx == nil || execCtx.Err() == nil) {
			errStream = &Error{
				Code:       ErrorCodeFirstTokenTimeout,
				Message:    "first-token timeout: upstream did not respond within configured limit",
				Retryable:  true,
				HTTPStatus: http.StatusGatewayTimeout,
			}
		}
		if errStream != nil && !timedOut.Load() && strings.TrimSpace(auth.ProxyPool) != "" && m.rtProvider != nil {
			proxyLimit := 1
			if lp, ok := m.rtProvider.(interface{ ProxyPoolAttemptLimit(*Auth) int }); ok {
				proxyLimit = lp.ProxyPoolAttemptLimit(auth)
				if proxyLimit > 4 {
					proxyLimit = 4
				}
			}
			for pAttempt := 1; pAttempt < proxyLimit; pAttempt++ {
				status := statusCodeFromError(errStream)
				isRetryable := status == http.StatusForbidden ||
					status == http.StatusTooManyRequests ||
					status == http.StatusBadGateway ||
					status == http.StatusServiceUnavailable ||
					status == http.StatusGatewayTimeout ||
					isTransientTransportError(errStream)
				if !isRetryable || execCtx.Err() != nil {
					break
				}
				if rt := m.roundTripperFor(auth); rt != nil {
					attemptCtx = context.WithValue(attemptCtx, roundTripperContextKey{}, rt)
					attemptCtx = context.WithValue(attemptCtx, "cliproxy.roundtripper", rt)
				}
				startRetry := time.Now()
				streamResult, errStream = executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
				syncActiveAuth()
				errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
				durationStream = time.Since(startRetry)
				if errStream == nil {
					break
				}
			}
		}
		if errStream != nil {
			if timer != nil {
				timer.Stop()
			}
			abandonAttempt(streamResult)
			if isHomeExecutorPluginUnavailableError(errStream) {
				return nil, errStream
			}
			if errCtx := execCtx.Err(); errCtx != nil {
				m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errStream, ephemeralResult, executionSeq)
				return nil, errCtx
			}
			if allowRetry && !ephemeralResult {
				alreadyTried := didRefreshOnUnauthorized
				refreshed, okRefresh := m.tryRefreshAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, errStream, alreadyTried, execOpts.Headers)
				if okRefresh {
					preRefreshStreamErr = errStream
					auth = refreshed
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					if executionModel == "" {
						if rebuilt, _, changed := m.rebuildRequestAfterRefresh(auth, routeModel, execReq.Model, execReq); changed {
							execReq = rebuilt
						}
					}
					execCtx = m.newUpstreamAttemptContext(execCtx)
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
					activeAuth.Store(auth)
					attemptCtx = startAttempt(execCtx)
					startRetry := time.Now()
					streamResult, errStream = executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
					syncActiveAuth()
					errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
					durationRetry := time.Since(startRetry)
					if errStream != nil {
						abandonAttempt(streamResult)
						warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationRetry, errStream)
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errStream, ephemeralResult, executionSeq)
							return nil, errCtx
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationStream, errStream)
				}
			} else {
				warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationStream, errStream)
			}
		}
		if !ephemeralResult {
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errStream); errCancel != nil {
				abandonAttempt(streamResult)
				return nil, errCancel
			}
		}
		streamResult, errStream = validateStreamResult(streamResult, errStream)
		errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
		if errStream != nil {
			abandonAttempt(streamResult)
			recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, errStream)
			rerr := resultErrorFromError(errStream)
			action, okAction := matchRequestScopedErrorAction(auth, errStream, m.requestScopedErrorConfig(execCtx))
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			result.RetryAfter = retryAfterFromError(errStream)
			if isCredentialScopedError(errStream) {
				result.CredentialScope = true
			}
			applyRequestScopedActionToResult(action, okAction, &result)
			m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
			errStream = annotateTrustedRetryAfterByHint(errStream)
			if okAction && !isRequestStopError(errStream) && !isTOSViolationError(errStream) && !isRequestScopedStop(action, okAction) {
				errStream = wrapRequestScopedContinueError(errStream)
			}
			if hasUpstreamExecutionAttempt(errStream) {
				syncPreferredUpstreamError(&upstreamErr, errStream)
			} else if preRefreshStreamErr != nil {
				syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
			}
			if isRequestStopError(errStream) {
				return nil, errStream
			}
			if isTOSViolationError(errStream) {
				if isRequestScopedStop(action, okAction) {
					return nil, wrapRequestStopError(errStream)
				}
				return nil, errStream
			}
			if okAction {
				if isRequestScopedStop(action, okAction) {
					return nil, wrapRequestStopError(errStream)
				}
				if isRequestTerminatedError(errStream) {
					return nil, errStream
				}
				lastErr = errStream
				if result.CredentialScope {
					return nil, preferredExecutionAttemptError(errStream, upstreamErr)
				}
				continue
			}
			if isTerminalRequestStopError(errStream) || isRequestInvalidError(errStream) || cliproxyexecutor.IsUpstreamWebsocketTurnError(errStream) {
				return nil, errStream
			}
			lastErr = errStream
			if result.CredentialScope {
				return nil, preferredExecutionAttemptError(errStream, upstreamErr)
			}
			continue
		}

		var preRefreshBootstrapErr error
		var preRefreshBootstrapHeaders http.Header
		buffered, closed, bootstrapErr := readStreamBootstrap(attemptCtx, streamResult.Chunks)
		if timer != nil {
			timer.Stop()
		}
		if bootstrapErr != nil && timedOut.Load() && (execCtx == nil || execCtx.Err() == nil) {
			bootstrapErr = &Error{
				Code:       ErrorCodeFirstTokenTimeout,
				Message:    "first-token timeout: upstream credential did not produce initial token within configured limit",
				Retryable:  true,
				HTTPStatus: http.StatusGatewayTimeout,
			}
		}
		bootstrapErr = markUpstreamExecutionAttemptFromContext(attemptCtx, bootstrapErr)
		if bootstrapErr != nil {
			abandonAttempt(streamResult)
			if errCtx := execCtx.Err(); errCtx != nil {
				m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, bootstrapErr, ephemeralResult, executionSeq)
				return nil, errCtx
			}
			if allowRetry && !ephemeralResult {
				alreadyTried := didRefreshOnUnauthorized
				refreshed, okRefresh := m.tryRefreshAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, bootstrapErr, alreadyTried, execOpts.Headers)
				if okRefresh {
					preRefreshBootstrapErr = bootstrapErr
					preRefreshBootstrapHeaders = streamResult.Headers
					auth = refreshed
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					if executionModel == "" {
						if rebuilt, _, changed := m.rebuildRequestAfterRefresh(auth, routeModel, execReq.Model, execReq); changed {
							execReq = rebuilt
						}
					}
					execCtx = m.newUpstreamAttemptContext(execCtx)
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
					activeAuth.Store(auth)
					attemptCtx = startAttempt(execCtx)
					startRetry := time.Now()
					var retryTimedOut atomic.Bool
					var retryTimer *time.Timer
					if firstTokenDeadline > 0 && failoverAvailable && execCtx != nil {
						retryTimer = time.AfterFunc(firstTokenDeadline, func() {
							retryTimedOut.Store(true)
							cancelCurrentAttempt()
						})
					}
					retryStream, retryErr := executor.ExecuteStream(attemptCtx, auth, execReq, execOpts)
					syncActiveAuth()
					retryErr = markUpstreamExecutionAttemptFromContext(attemptCtx, retryErr)
					if retryErr != nil && retryTimedOut.Load() && (execCtx == nil || execCtx.Err() == nil) {
						retryErr = &Error{
							Code:       ErrorCodeFirstTokenTimeout,
							Message:    "first-token timeout: upstream did not respond within configured limit",
							Retryable:  true,
							HTTPStatus: http.StatusGatewayTimeout,
						}
					}
					retryStream, retryErr = validateStreamResult(retryStream, retryErr)
					retryErr = markUpstreamExecutionAttemptFromContext(attemptCtx, retryErr)
					if retryErr != nil {
						if retryTimer != nil {
							retryTimer.Stop()
						}
						abandonAttempt(retryStream)
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, retryErr, ephemeralResult, executionSeq)
							return nil, errCtx
						}
						bootstrapErr = retryErr
						warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startRetry), bootstrapErr)
						streamResult = &cliproxyexecutor.StreamResult{}
					} else {
						streamResult = retryStream
						buffered, closed, bootstrapErr = readStreamBootstrap(attemptCtx, streamResult.Chunks)
						if retryTimer != nil {
							retryTimer.Stop()
						}
						if bootstrapErr != nil && retryTimedOut.Load() && (execCtx == nil || execCtx.Err() == nil) {
							bootstrapErr = &Error{
								Code:       ErrorCodeFirstTokenTimeout,
								Message:    "first-token timeout: upstream credential did not produce initial token within configured limit",
								Retryable:  true,
								HTTPStatus: http.StatusGatewayTimeout,
							}
						}
						bootstrapErr = markUpstreamExecutionAttemptFromContext(attemptCtx, bootstrapErr)
						if bootstrapErr != nil {
							abandonAttempt(streamResult)
						}
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, bootstrapErr, ephemeralResult, executionSeq)
							abandonAttempt(streamResult)
							return nil, errCtx
						}
						if bootstrapErr != nil {
							warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startRetry), bootstrapErr)
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), bootstrapErr)
				}
			} else {
				warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), bootstrapErr)
			}
		}
		if !ephemeralResult {
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, bootstrapErr); errCancel != nil {
				abandonAttempt(streamResult)
				return nil, errCancel
			}
		}
		if bootstrapErr != nil {
			abandonAttempt(streamResult)
			recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, bootstrapErr)
			if !hasUpstreamExecutionAttempt(bootstrapErr) {
				if preRefreshBootstrapErr != nil {
					syncPreferredUpstreamError(&upstreamErr, newStreamBootstrapError(preRefreshBootstrapErr, preRefreshBootstrapHeaders))
				} else if preRefreshStreamErr != nil {
					syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
				}
			}
			action, okAction := matchRequestScopedErrorAction(auth, bootstrapErr, m.requestScopedErrorConfig(execCtx))
			if okAction {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				applyRequestScopedActionToResult(action, okAction, &result)
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				if isRequestStopError(bootstrapErr) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, headerErr
				}
				if isTOSViolationError(bootstrapErr) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					if isRequestScopedStop(action, okAction) {
						return nil, wrapRequestStopError(headerErr)
					}
					return nil, headerErr
				}
				if isRequestScopedStop(action, okAction) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, wrapRequestStopError(headerErr)
				}
				bootstrapErr = wrapRequestScopedContinueError(bootstrapErr)
				bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				if isRequestTerminatedError(bootstrapErr) {
					return nil, bootstrapErr
				}
				lastErr = bootstrapErr
				if result.CredentialScope {
					currentErr := bootstrapErr
					return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
				}
				continue
			}
			if isTerminalRequestStopError(bootstrapErr) || isTOSViolationError(bootstrapErr) || isRequestInvalidError(bootstrapErr) || cliproxyexecutor.IsUpstreamWebsocketTurnError(bootstrapErr) {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				return nil, newStreamHeaderError(bootstrapErr, streamResult.Headers)
			}
			if idx < len(execModels)-1 {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				lastErr = bootstrapErr
				if result.CredentialScope {
					currentErr := bootstrapErr
					return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
				}
				continue
			}
			rerr := resultErrorFromError(bootstrapErr)
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			result.RetryAfter = retryAfterFromError(bootstrapErr)
			if isCredentialScopedError(bootstrapErr) {
				result.CredentialScope = true
			}
			m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
			bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
			bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
			syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
			currentErr := bootstrapErr
			return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
		}

		if closed || len(buffered) == 0 {
			cancelCurrentAttempt()
			if !closed && !attemptCleaned {
				attemptCleaned = true
				discardStreamChunks(streamResult.Chunks)
			}
			emptyErr := markUpstreamExecutionAttemptFromContext(attemptCtx, &Error{Code: "empty_stream", Message: "upstream stream closed before first payload", Retryable: true})
			recordAntigravityAttemptedModelFromAttempt(ctx, execCtx, provider, auth.ID, resultModel, emptyErr)
			currentErr := newStreamBootstrapError(emptyErr, streamResult.Headers)
			if hasUpstreamExecutionAttempt(emptyErr) {
				syncPreferredUpstreamError(&upstreamErr, currentErr)
			} else if preRefreshBootstrapErr != nil {
				syncPreferredUpstreamError(&upstreamErr, newStreamBootstrapError(preRefreshBootstrapErr, preRefreshBootstrapHeaders))
			} else if preRefreshStreamErr != nil {
				syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
			}
			warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), emptyErr)
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(emptyErr), Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
			if idx < len(execModels)-1 {
				lastErr = emptyErr
				continue
			}
			return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
		}

		attemptAliasResult := resolveAttemptAliasResult(routing, auth, routeModel, execModel, aliasResult)
		handoffCancel := cancelAttempt
		cancelAttempt = nil
		return m.wrapStreamResultWithCancel(execCtx, auth.Clone(), provider, resultModel, routeModel, streamResult.Headers, buffered, streamResult.Chunks, attemptAliasResult, ephemeralResult, execOpts, executionSeq, handoffCancel), nil
	}
	if lastErr == nil {
		lastErr = &Error{Code: "auth_not_found", Message: "no upstream model available"}
	}
	return nil, preferredExecutionAttemptError(lastErr, upstreamErr)
}
