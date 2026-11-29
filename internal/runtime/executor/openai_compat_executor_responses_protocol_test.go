package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const bareResponsesBody = `{"id":"resp_1","object":"response","model":"m","status":"completed",` +
	`"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],` +
	`"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`

func newResponsesCompatExecutor(serverURL string) *OpenAICompatExecutor {
	return NewOpenAICompatExecutor("openai-compatibility", &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name:     "zen",
			BaseURL:  serverURL + "/v1",
			Protocol: "responses",
		}},
	})
}

func responsesCompatAuth(serverURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"base_url":     serverURL + "/v1",
			"api_key":      "test",
			"compat_name":  "zen",
			"provider_key": "zen",
		},
	}
}

func TestOpenAICompatExecutorResponsesProtocolNonStream(t *testing.T) {
	var gotPath string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":" + bareResponsesBody + "}\n\n"))
	}))
	defer server.Close()

	executor := newResponsesCompatExecutor(server.URL)
	resp, err := executor.Execute(context.Background(), responsesCompatAuth(server.URL), cliproxyexecutor.Request{
		Model:   "muse-spark-1.3-contributor-free",
		Payload: []byte(`{"model":"muse-spark-1.3-contributor-free","messages":[{"role":"user","content":"say ok"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if gotPath != "/v1/responses" {
		t.Fatalf("upstream path = %q, want %q", gotPath, "/v1/responses")
	}
	if !gjson.GetBytes(gotBody, "input").Exists() {
		t.Fatalf("expected input in upstream body, got %s", string(gotBody))
	}
	if gjson.GetBytes(gotBody, "messages").Exists() {
		t.Fatalf("unexpected messages in upstream body: %s", string(gotBody))
	}
	if gjson.GetBytes(gotBody, "stream_options").Exists() {
		t.Fatalf("unexpected stream_options in upstream body: %s", string(gotBody))
	}
	if !gjson.GetBytes(gotBody, "stream").Bool() {
		t.Fatalf("responses upstream must always be asked to stream (free-tier gate): %s", string(gotBody))
	}
	content := gjson.GetBytes(resp.Payload, "choices.0.message.content")
	if content.String() != "ok" {
		t.Fatalf("client content = %q, want %q; payload=%s", content.String(), "ok", string(resp.Payload))
	}
}

func TestOpenAICompatExecutorResponsesProtocolStream(t *testing.T) {
	var gotPath string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":" + bareResponsesBody + "}\n\n"))
	}))
	defer server.Close()

	executor := newResponsesCompatExecutor(server.URL)
	result, err := executor.ExecuteStream(context.Background(), responsesCompatAuth(server.URL), cliproxyexecutor.Request{
		Model:   "muse-spark-1.3-contributor-free",
		Payload: []byte(`{"model":"muse-spark-1.3-contributor-free","stream":true,"messages":[{"role":"user","content":"say ok"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream error: %v", err)
	}
	if gotPath != "/v1/responses" {
		t.Fatalf("upstream path = %q, want %q", gotPath, "/v1/responses")
	}
	if gjson.GetBytes(gotBody, "stream_options").Exists() {
		t.Fatalf("unexpected stream_options in upstream body: %s", string(gotBody))
	}

	var streamed strings.Builder
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream error: %v", chunk.Err)
		}
		streamed.Write(chunk.Payload)
	}
	if !strings.Contains(streamed.String(), "ok") {
		t.Fatalf("streamed payload missing content: %q", streamed.String())
	}
}

func TestOpenCodeZenHeaderAndAutoProtocolRouting(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://opencode.ai/zen/v1/chat/completions", nil)
	applyOpenCodeZenHeaders(req, "https://opencode.ai/zen/v1", "")

	if got := req.Header.Get("Authorization"); got != "Bearer public" {
		t.Fatalf("Authorization = %q, want Bearer public", got)
	}
	if got := req.Header.Get("User-Agent"); !strings.HasPrefix(got, "opencode/") {
		t.Fatalf("User-Agent = %q, want opencode/...", got)
	}
	if got := req.Header.Get("x-opencode-client"); got != "cli" {
		t.Fatalf("x-opencode-client = %q, want cli", got)
	}
	if got := req.Header.Get("x-opencode-project"); got != "global" {
		t.Fatalf("x-opencode-project = %q, want global", got)
	}
	if sess := req.Header.Get("x-opencode-session"); !strings.HasPrefix(sess, "ses_") || len(sess) != 30 {
		t.Fatalf("x-opencode-session = %q, want 30-char ses_...", sess)
	}
	if reqID := req.Header.Get("x-opencode-request"); !strings.HasPrefix(reqID, "msg_") || len(reqID) != 30 {
		t.Fatalf("x-opencode-request = %q, want 30-char msg_...", reqID)
	}

	// Verify model-based protocol selection under opencode.ai/zen
	if !providerUsesResponsesProtocol(nil, "muse-spark-1.3-contributor-free", "https://opencode.ai/zen/v1") {
		t.Fatal("muse-spark-1.3-contributor-free on opencode.ai/zen must select Responses protocol")
	}
	if providerUsesResponsesProtocol(nil, "big-pickle", "https://opencode.ai/zen/v1") {
		t.Fatal("big-pickle on opencode.ai/zen must remain on chat/completions protocol")
	}
	if !isOpenCodeZenSystemOneModel("jev-1.13-free") {
		t.Fatal("jev-1.13-free must be recognized as SystemOne model")
	}
}

func TestCompletedResponseEnvelope(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "bare object gets completed event", in: bareResponsesBody, want: "response.completed"},
		{name: "incomplete status keeps event type", in: `{"id":"r","status":"incomplete","output":[]}`, want: "response.incomplete"},
		{name: "typed payload passes through", in: `{"type":"response.completed","response":{"id":"r"}}`, want: "response.completed"},
		{name: "non json passes through", in: "not json", want: ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			out := completedResponseEnvelope([]byte(testCase.in))
			if got := gjson.GetBytes(out, "type").String(); got != testCase.want {
				t.Fatalf("type = %q, want %q; out=%s", got, testCase.want, string(out))
			}
		})
	}
}

func TestEnsureZenGateToolsAndChatGateTools(t *testing.T) {
	payload := ensureZenGateTools([]byte(`{"model":"muse-spark-1.3-contributor-free","stream":true,"input":[]}`))
	if !gjson.GetBytes(payload, "tools.#(name==bash)").Exists() || !gjson.GetBytes(payload, "tools.#(name==read)").Exists() {
		t.Fatalf("bash/read tool missing after Responses injection: %s", payload)
	}

	chatPayload := ensureZenChatGateTools([]byte(`{"model":"big-pickle","messages":[]}`))
	if !gjson.GetBytes(chatPayload, "tools.#(function.name==bash)").Exists() || !gjson.GetBytes(chatPayload, "tools.#(function.name==read)").Exists() {
		t.Fatalf("bash/read tool missing after Chat injection: %s", chatPayload)
	}
}

func TestReassembleChatCompletionsSSE(t *testing.T) {
	sse := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":7,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"think\",\"content\":\"he\"}}]}\n\ndata: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":7,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	out, err := reassembleChatCompletionsSSE([]byte(sse))
	if err != nil {
		t.Fatalf("reassembleChatCompletionsSSE error: %v", err)
	}
	if got := gjson.GetBytes(out, "choices.0.message.content").String(); got != "hello" {
		t.Fatalf("content not concatenated, got %q: %s", got, out)
	}
	if got := gjson.GetBytes(out, "choices.0.message.reasoning_content").String(); got != "think" {
		t.Fatalf("reasoning_content not preserved, got %q: %s", got, out)
	}
}
func TestOpenCodeZenSystemOneMapping(t *testing.T) {
	if !isOpenCodeZenSystemOneModel("jev-1.13-free") {
		t.Fatal("expected jev-1.13-free to be recognized as system one model")
	}
	if !isOpenCodeZenSystemOneModel("opencode-free/jev-1.13-free") {
		t.Fatal("expected opencode-free/jev-1.13-free to be recognized as system one model")
	}

	inputPayload := []byte(`{
		"model": "opencode-free/jev-1.13-free",
		"state": "Pre-registered quality gate",
		"questions": {
			"q1": {"type": "choice", "prompt": "How to treat?", "options": ["opt A", "opt B"]},
			"q2": {"type": "boolean", "prompt": "Is tie-break reasonable?"}
		}
	}`)

	transformed := buildOpenCodeSystemOneRequest("opencode-free/jev-1.13-free", inputPayload)
	if gotModel := gjson.GetBytes(transformed, "model").String(); gotModel != "jev-1.13-free" {
		t.Fatalf("expected stripped model jev-1.13-free, got %q", gotModel)
	}
	if gotQ1Type := gjson.GetBytes(transformed, "questions.q1.type").String(); gotQ1Type != "noul" {
		t.Fatalf("expected q1 type noul, got %q", gotQ1Type)
	}
	if gotQ2Type := gjson.GetBytes(transformed, "questions.q2.type").String(); gotQ2Type != "noul" {
		t.Fatalf("expected q2 type noul, got %q", gotQ2Type)
	}
}
func TestOpenCodeZenSystemOneEndToEnd(t *testing.T) {
	var gotPath string
	var gotBody []byte
	var gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUA = r.Header.Get("User-Agent")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.13-free","answers":{"q1":{"type":"noul","noul":0.85},"q2":{"type":"noul","noul":0.20}},"usage":{"input_tokens":100,"output_tokens":20}}`))
	}))
	defer server.Close()

	executor := NewOpenAICompatExecutor("openai-compatibility", &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name:    "opencode-free",
			BaseURL: server.URL + "/zen/v1",
		}},
	})

	auth := &cliproxyauth.Auth{
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"base_url":     server.URL + "/zen/v1",
			"compat_name":  "opencode-free",
			"provider_key": "opencode-free",
		},
	}

	inputPayload := []byte(`{
		"model": "opencode-free/jev-1.13-free",
		"state": "Test evaluation context",
		"questions": {
			"q1": {"type": "choice", "prompt": "Choose A or B", "options": ["A", "B"]},
			"q2": {"type": "boolean", "prompt": "Is valid?"}
		}
	}`)

	resp, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "opencode-free/jev-1.13-free",
		Payload: inputPayload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if gotPath != "/zen/v1/systemone" {
		t.Fatalf("upstream path = %q, want %q", gotPath, "/zen/v1/systemone")
	}
	if !strings.HasPrefix(gotUA, "opencode/") {
		t.Fatalf("upstream UA missing opencode prefix: %q", gotUA)
	}
	if gotModel := gjson.GetBytes(gotBody, "model").String(); gotModel != "jev-1.13-free" {
		t.Fatalf("upstream body model = %q, want jev-1.13-free", gotModel)
	}
	content := gjson.GetBytes(resp.Payload, "choices.0.message.content").String()
	if !strings.Contains(content, `"q1"`) || !strings.Contains(content, `"q2"`) {
		t.Fatalf("response choices.0.message.content does not contain answers: %s", content)
	}
}
func TestOpenCodeZenSystemOneStreamEndToEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.13-free","answers":{"q1":{"type":"noul","noul":0.85}},"usage":{"input_tokens":100,"output_tokens":20}}`))
	}))
	defer server.Close()

	executor := NewOpenAICompatExecutor("openai-compatibility", &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name:    "opencode-free",
			BaseURL: server.URL + "/zen/v1",
		}},
	})

	auth := &cliproxyauth.Auth{
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"base_url":     server.URL + "/zen/v1",
			"compat_name":  "opencode-free",
			"provider_key": "opencode-free",
		},
	}

	inputPayload := []byte(`{
		"model": "opencode-free/jev-1.13-free",
		"state": "Test streaming context",
		"questions": {
			"q1": {"type": "boolean", "prompt": "Is true?"}
		}
	}`)

	res, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "opencode-free/jev-1.13-free",
		Payload: inputPayload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream failed: %v", err)
	}

	var receivedChunks []string
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		receivedChunks = append(receivedChunks, string(chunk.Payload))
	}
	allChunks := strings.Join(receivedChunks, "")
	if !strings.Contains(allChunks, "q1") {
		t.Fatalf("stream result missing q1 answers: %s", allChunks)
	}
}

func TestCompatSystemOneProvidersRoutingAndNormalization(t *testing.T) {
	if got := systemOneUpstreamURL("https://api.liquid.ai/openai/v1", "d1.2-ultra", systemOneEndpoint); got != "https://api.liquid.ai/decisions/v1/systemone" {
		t.Fatalf("liquid URL = %q, want https://api.liquid.ai/decisions/v1/systemone", got)
	}
	if got := systemOneUpstreamURL("https://inference.baseten.co/v1", "decision-models/baseten-bison-latest", systemOneEndpoint); got != "https://inference.baseten.co/v1/systemone" {
		t.Fatalf("baseten URL = %q, want https://inference.baseten.co/v1/systemone", got)
	}
	if got := systemOneUpstreamURL("https://api.cloudflare.com/client/v4/accounts/abc/ai/v1", "@cf/cloudflare/clef-omni", systemOneEndpoint); got != "https://api.cloudflare.com/client/v4/accounts/abc/ai/run/@cf/cloudflare/clef-omni" {
		t.Fatalf("cloudflare URL = %q", got)
	}

	// Liquid AI extracts image/audio blocks into top-level images/audio and preserves choice/noul
	liqReq := buildCompatSystemOneRequest("https://api.liquid.ai/openai/v1", "d1.2", []byte(`{
		"model": "d1.2",
		"state": [{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"audio","data":"BBBB","mime_type":"audio/wav"}],
		"questions": {
			"q1": {"type": "choice", "prompt": "Pick one", "options": ["A", "B"]},
			"q2": {"type": "boolean", "prompt": "Ok?"}
		}
	}`))
	if gjson.GetBytes(liqReq, "questions.q1.type").String() != "choice" {
		t.Fatalf("liquid q1 type should stay choice: %s", liqReq)
	}
	if gjson.GetBytes(liqReq, "questions.q1.criteria.A").String() != "A" {
		t.Fatalf("liquid q1 options should normalize to criteria: %s", liqReq)
	}
	if gjson.GetBytes(liqReq, "questions.q2.type").String() != "noul" {
		t.Fatalf("liquid q2 boolean should normalize to noul: %s", liqReq)
	}
	if gjson.GetBytes(liqReq, "state").String() != "hi" {
		t.Fatalf("liquid text state = %q, want hi", gjson.GetBytes(liqReq, "state").String())
	}
	if gjson.GetBytes(liqReq, "images.0").String() != "data:image/png;base64,AAAA" {
		t.Fatalf("liquid images.0 missing: %s", liqReq)
	}
	if gjson.GetBytes(liqReq, "audio.0").String() != "data:audio/wav;base64,BBBB" {
		t.Fatalf("liquid audio.0 missing: %s", liqReq)
	}

	// Baseten resolves friendly alias bison -> decision-models/baseten-bison-latest and wraps array state into state.messages
	basReq := buildCompatSystemOneRequest("https://inference.baseten.co/v1", "bison", []byte(`{
		"model": "bison",
		"state": [{"type":"text","text":"hello"},{"type":"image","data":"CCCC","mime_type":"image/png"}],
		"questions": {"q1": {"type": "noul", "instructions": "ok?"}}
	}`))
	if got := gjson.GetBytes(basReq, "model").String(); got != "decision-models/baseten-bison-latest" {
		t.Fatalf("baseten model = %q, want decision-models/baseten-bison-latest", got)
	}
	if gjson.GetBytes(basReq, "state.messages.0.content.1.image_url.url").String() != "data:image/png;base64,CCCC" {
		t.Fatalf("baseten state.messages image_url missing: %s", basReq)
	}

	// Cloudflare rewrites model to short name, extracts images/audio/videos, and unwraps result envelope
	cfReq := buildCompatSystemOneRequest("https://api.cloudflare.com/client/v4/accounts/abc/ai/v1", "@cf/cloudflare/clef-omni", []byte(`{
		"model": "@cf/cloudflare/clef-omni",
		"state": [{"type":"text","text":"hello"},{"type":"image","data":"DDDD","mime_type":"image/png"},{"type":"audio","data":"EEEE","mime_type":"audio/wav"},{"type":"video","data":"FFFF","mime_type":"video/mp4"}],
		"questions": {"q1": {"type": "noul", "instructions": "ok?"}}
	}`))
	if got := gjson.GetBytes(cfReq, "model").String(); got != "clef-omni" {
		t.Fatalf("cloudflare model = %q, want clef-omni", got)
	}
	if gjson.GetBytes(cfReq, "images.0").String() != "data:image/png;base64,DDDD" ||
		gjson.GetBytes(cfReq, "audio.0").String() != "data:audio/wav;base64,EEEE" ||
		gjson.GetBytes(cfReq, "videos.0").String() != "data:video/mp4;base64,FFFF" {
		t.Fatalf("cloudflare multimodal extraction failed: %s", cfReq)
	}
	unwrapped := unwrapCompatSystemOneResponse("https://api.cloudflare.com/client/v4/accounts/abc/ai/v1", []byte(`{"result":{"model":"clef-flash","answers":{"q1":{"type":"noul","noul":0.9}},"usage":{"input_tokens":10,"output_tokens":0}},"success":true}`))
	if !gjson.GetBytes(unwrapped, "answers.q1.noul").Exists() {
		t.Fatalf("cloudflare unwrap failed: %s", unwrapped)
	}
}

func TestCompatSystemOneNativeEndpointReturnsRawAnswers(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"model":"clef","answers":{"q1":{"type":"noul","noul":0.91}},"usage":{"input_tokens":42,"output_tokens":0}},"success":true}`))
	}))
	defer server.Close()

	// Simulate Cloudflare URL pattern via host header/path check using systemOneUpstreamURL directly for URL,
	// and test native /v1/systemone response passthrough via Baseten-style /v1/systemone.
	basetenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"decision-models/baseten-bison-latest","answers":{"q1":{"type":"noul","noul":0.88}},"usage":{"input_tokens":55,"output_tokens":1}}`))
	}))
	defer basetenServer.Close()

	// Use a URL containing baseten.co? No, httptest uses 127.0.0.1, so test OpenCode Zen /v1/systemone native passthrough!
	executor := NewOpenAICompatExecutor("openai-compatibility", &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name:    "opencode-free",
			BaseURL: server.URL + "/zen/v1",
		}},
	})
	auth := &cliproxyauth.Auth{
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"base_url":     server.URL + "/zen/v1",
			"compat_name":  "opencode-free",
			"provider_key": "opencode-free",
		},
	}
	resp, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "jev-1.13-free",
		Payload: []byte(`{"model":"jev-1.13-free","state":"hi","questions":{"q1":{"type":"noul","instructions":"ok?"}}}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Metadata:     map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/systemone"},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if gotPath != "/zen/v1/systemone" {
		t.Fatalf("gotPath = %q, want /zen/v1/systemone", gotPath)
	}
	if !gjson.GetBytes(resp.Payload, "result.answers.q1.noul").Exists() {
		t.Fatalf("expected raw SystemOne JSON on /v1/systemone, got: %s", resp.Payload)
	}
}
