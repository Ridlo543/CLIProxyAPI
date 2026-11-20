package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestDeepSeekWebTools_MessagesToPrompt(t *testing.T) {
	messages := []any{
		map[string]any{"role": "system", "content": "You are a helpful assistant."},
		map[string]any{"role": "user", "content": "Hello!"},
		map[string]any{"role": "assistant", "content": "Hi there!"},
		map[string]any{"role": "user", "content": "How are you?"},
	}
	prompt := messagesToDeepSeekPrompt(messages, 0)
	if !strings.Contains(prompt, "You are a helpful assistant.") {
		t.Fatalf("expected prompt to contain system text, got: %s", prompt)
	}
	if !strings.Contains(prompt, "User: Hello!") {
		t.Fatalf("expected prompt to contain turn 1, got: %s", prompt)
	}
	if !strings.Contains(prompt, "Assistant: Hi there!") {
		t.Fatalf("expected prompt to contain assistant response, got: %s", prompt)
	}
	if !strings.Contains(prompt, "User: How are you?") {
		t.Fatalf("expected prompt to contain final user turn, got: %s", prompt)
	}
}

func TestDeepSeekWebTools_ToolSerializationAndParsing(t *testing.T) {
	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "execute_command",
				"description": "Run shell command",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{"type": "string"},
					},
					"required": []any{"command"},
				},
			},
		},
	}

	nonce := "secret123"
	prompt := serializeDeepSeekToolPrompt(tools, nonce)
	if !strings.Contains(prompt, `"_nonce": "secret123"`) {
		t.Fatalf("expected tool prompt to contain nonce, got: %s", prompt)
	}
	if !strings.Contains(prompt, "execute_command") {
		t.Fatalf("expected tool prompt to list execute_command, got: %s", prompt)
	}

	// 1. Standard <tool> envelope
	rawReply := `I will execute the command for you:
<tool>{"name": "execute_command", "arguments": {"command": "ls -la"}, "_nonce": "secret123"}</tool>
Done.`
	content, calls := parseDeepSeekToolCalls(rawReply, "call-1", tools, nonce)
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	if calls[0].Function.Name != "execute_command" {
		t.Fatalf("call name = %s, want execute_command", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("unmarshal args: %v", err)
	}
	if args["command"] != "ls -la" {
		t.Fatalf("command arg = %v, want ls -la", args["command"])
	}
	if strings.Contains(content, "<tool>") {
		t.Fatalf("expected <tool> to be stripped, got: %s", content)
	}

	// 2. DSML dialect envelope
	dsmlReply := `Calling tool:
<｜｜DSML｜｜ calls><｜｜DSML｜｜ invoke name="execute_command"><｜｜DSML｜｜ parameter name="command">whoami</｜｜DSML｜｜ parameter><｜｜DSML｜｜ parameter name="_nonce" string="true">secret123</｜｜DSML｜｜ parameter></｜｜DSML｜｜ invoke></｜｜DSML｜｜ calls>`
	_, dsmlCalls := parseDeepSeekToolCalls(dsmlReply, "call-2", tools, nonce)
	if len(dsmlCalls) != 1 {
		t.Fatalf("expected 1 DSML call, got %d", len(dsmlCalls))
	}
	if dsmlCalls[0].Function.Name != "execute_command" {
		t.Fatalf("dsml call name = %s, want execute_command", dsmlCalls[0].Function.Name)
	}

	// 3. Nonce mismatch rejection
	mismatchReply := `<tool>{"name": "execute_command", "arguments": {"command": "evil"}, "_nonce": "wrong-nonce"}</tool>`
	_, mismatchCalls := parseDeepSeekToolCalls(mismatchReply, "call-3", tools, nonce)
	if len(mismatchCalls) != 0 {
		t.Fatalf("expected nonce mismatch to be rejected, got %d calls", len(mismatchCalls))
	}
}

func TestDeepSeekWebExecutor_ExecuteMock(t *testing.T) {
	// Mock DeepSeek Web server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/users/current":
			if r.Header.Get("Authorization") != "Bearer test-user-token" {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"biz_data": map[string]any{
						"token": "test-access-token",
						"email": "user@example.com",
					},
				},
			})
		case "/api/v0/chat_session/create":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"biz_data": map[string]any{
						"chat_session": map[string]any{"id": "session-123"},
					},
				},
			})
		case "/api/v0/chat/create_pow_challenge":
			// Return precomputed PoW challenge matching deepseek_pow_test
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"biz_data": map[string]any{
						"challenge": map[string]any{
							"algorithm":   deepSeekPowAlgorithm,
							"challenge":   "8b75493af18a0ece542541e2e9f30ca73b5411d8610d448acee6144768c92a08",
							"salt":        "salt123",
							"difficulty":  100,
							"expire_at":   1700000000,
							"signature":   "sig-test",
							"target_path": "/api/v0/chat/completion",
						},
					},
				},
			})
		case "/api/v0/chat/completion":
			if r.Header.Get("X-Ds-Pow-Response") == "" {
				http.Error(w, "Missing PoW", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("data: {\"p\":\"response/fragments\",\"v\":[{\"type\":\"THINK\",\"content\":\"Let me think...\"}]}\n\n"))
			flusher.Flush()
			_, _ = w.Write([]byte("data: {\"p\":\"response/fragments\",\"v\":[{\"type\":\"RESPONSE\",\"content\":\"Hello from DeepSeek Web!\"}]}\n\n"))
			flusher.Flush()
			_, _ = w.Write([]byte("data: {\"p\":\"response/status\",\"v\":\"FINISHED\"}\n\n"))
			flusher.Flush()
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			flusher.Flush()
		case "/api/v0/chat_session/delete":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	exec := NewDeepSeekWebExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "deepseek-web-test.json",
		Provider: "deepseek-web",
		Metadata: map[string]any{
			"user_token": "test-user-token",
		},
	}

	if exec.Identifier() != "deepseek-web" {
		t.Fatalf("identifier = %s, want deepseek-web", exec.Identifier())
	}
	if exec.RequestToFormat(cliproxyexecutor.Request{}, cliproxyexecutor.Options{}) != sdktranslator.FormatOpenAI {
		t.Fatal("expected FormatOpenAI")
	}
	token := extractDeepSeekUserToken(auth)
	if token != "test-user-token" {
		t.Fatalf("extractDeepSeekUserToken = %s, want test-user-token", token)
	}
	countResp, err := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{Payload: []byte("hello world")}, cliproxyexecutor.Options{})
	if err != nil || len(countResp.Payload) == 0 {
		t.Fatalf("CountTokens error = %v", err)
	}
}

func TestParseDeepSeekSSEData(t *testing.T) {
	// 1. Full fragments array in response/fragments
	path := "content"
	f1 := parseDeepSeekSSEData(`{"p":"response/fragments","v":[{"type":"THINK","content":"thinking step"},{"type":"RESPONSE","content":"answer step"}]}`, false, &path)
	if len(f1) != 2 {
		t.Fatalf("expected 2 fragments, got %d", len(f1))
	}
	if f1[0].Path != "thinking" || f1[0].Text != "thinking step" {
		t.Fatalf("unexpected f1[0]: %+v", f1[0])
	}
	if f1[1].Path != "content" || f1[1].Text != "answer step" {
		t.Fatalf("unexpected f1[1]: %+v", f1[1])
	}

	// 2. v is response object
	f2 := parseDeepSeekSSEData(`{"v":{"response":{"thinking_enabled":true,"fragments":[{"type":"THINK","content":"more thinking"}]}}}`, true, &path)
	if len(f2) != 1 || f2[0].Path != "thinking" || f2[0].Text != "more thinking" {
		t.Fatalf("unexpected f2: %+v", f2)
	}

	// 3. v is direct string
	f3 := parseDeepSeekSSEData(`{"v":"just text"}`, false, &path)
	if len(f3) != 1 || f3[0].Text != "just text" {
		t.Fatalf("unexpected f3: %+v", f3)
	}
}
