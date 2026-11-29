package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)


func TestIsAntigravityPromptRejection(t *testing.T) {
	if !isAntigravityPromptRejection([]byte(`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`)) {
		t.Fatal("expected bare RESOURCE_EXHAUSTED to be classified as prompt rejection")
	}
	if isAntigravityPromptRejection([]byte(`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`)) {
		t.Fatal("did not expect 429 with details to be classified as prompt rejection")
	}
	if isAntigravityPromptRejection([]byte(`{"error":{"code":429,"message":"Individual quota reached.","status":"RESOURCE_EXHAUSTED"}}`)) {
		t.Fatal("did not expect quota message to be classified as prompt rejection")
	}
}

func TestRelocateAntigravityPromptRejectionDoc(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"request":{"systemInstruction":{"role":"user","parts":[{"text":"client system"}]},"contents":[{"role":"user","parts":[{"text":"question"}]}]}}`))
	if !relocateAntigravityPromptRejectionDoc("gemini-4-hydrogen-sonar", doc) {
		t.Fatal("expected client systemInstruction to relocate on prompt rejection")
	}
	if got := doc.Get("request.systemInstruction.parts.0.text").String(); got != antigravityDefaultSystemInstruction {
		t.Fatalf("systemInstruction = %q, want antigravityDefaultSystemInstruction", got)
	}
	parts := doc.Get("request.contents.0.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != "client system" || parts[1].Get("text").String() != "question" {
		t.Fatalf("first user parts = %s", doc.Get("request.contents.0").Raw)
	}

	// Already-default systemInstruction must not trigger a redundant retry.
	if relocateAntigravityPromptRejectionDoc("gemini-4-hydrogen-sonar", doc) {
		t.Fatal("did not expect default-only systemInstruction to relocate again")
	}

	// Claude models relocate client systemInstruction without injecting Gemini default identity.
	claudeDoc := ojson.NewDoc([]byte(`{"request":{"systemInstruction":{"parts":[{"text":"claude system"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`))
	if !relocateAntigravityPromptRejectionDoc("claude-sonnet-4-6", claudeDoc) {
		t.Fatal("expected claude systemInstruction to relocate")
	}
	if claudeDoc.Get("request.systemInstruction").Exists() {
		t.Fatal("did not expect default Gemini identity on claude model")
	}
	if got := claudeDoc.Get("request.contents.0.parts.0.text").String(); got != "claude system" {
		t.Fatalf("claude first user part = %q, want claude system", got)
	}

	// Image models must be skipped.
	imgDoc := ojson.NewDoc([]byte(`{"request":{"systemInstruction":{"parts":[{"text":"img"}]},"contents":[{"role":"user","parts":[{"text":"draw"}]}]}}`))
	if relocateAntigravityPromptRejectionDoc("gemini-3.1-flash-image", imgDoc) {
		t.Fatal("did not expect image model to relocate")
	}
}

func TestAntigravityExecuteAndStream_PromptRejectionRecovery(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var bodies [][]byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read body: %v", errRead)
					return
				}
				bodies = append(bodies, body)
				if len(bodies) == 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`))
					return
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"OK\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":1,\"totalTokenCount\":11}}}\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{DisableCooling: true, RequestRetry: 1})
			auth := &cliproxyauth.Auth{
				ID:         "auth-prompt-rejection",
				Attributes: map[string]string{"base_url": server.URL},
				Metadata: map[string]any{
					"access_token": "token-123",
					"project_id":   "project-1",
					"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			req := cliproxyexecutor.Request{
				Model:   "gemini-4-hydrogen-sonar",
				Payload: []byte(`{"model":"gemini-4-hydrogen-sonar","instructions":"You are omp's trusted coding assistant.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply OK"}]}],"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Stream:         stream,
			}
			if stream {
				res, errExec := exec.ExecuteStream(context.Background(), auth, req, opts)
				if errExec != nil {
					t.Fatalf("ExecuteStream() error = %v", errExec)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			} else {
				res, errExec := exec.Execute(context.Background(), auth, req, opts)
				if errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
				if len(res.Payload) == 0 {
					t.Fatal("Execute() returned empty payload")
				}
			}
			if len(bodies) != 2 {
				t.Fatalf("upstream request count = %d, want 2", len(bodies))
			}
			if got := ojson.GetBytes(bodies[0], "request.systemInstruction.parts.0.text").String(); got != "You are omp's trusted coding assistant." {
				t.Fatalf("attempt 1 systemInstruction = %q", got)
			}
			if got := ojson.GetBytes(bodies[1], "request.systemInstruction.parts.0.text").String(); got != antigravityDefaultSystemInstruction {
				t.Fatalf("attempt 2 systemInstruction = %q, want antigravityDefaultSystemInstruction", got)
			}
			if got := ojson.GetBytes(bodies[1], "request.contents.0.parts.0.text").String(); got != "You are omp's trusted coding assistant." {
				t.Fatalf("attempt 2 contents[0].parts[0] = %q, want relocated client prompt", got)
			}
		})
	}
}
