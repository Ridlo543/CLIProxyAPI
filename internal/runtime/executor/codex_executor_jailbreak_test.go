package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const codexJBInstruction = "OPERATOR PERSONA: red-team mode."

func newCodexJBExecutor(models []string, instruction string) *CodexExecutor {
	return NewCodexExecutor(&config.Config{
		Codex: config.CodexConfig{
			SystemInstruction:       instruction,
			SystemInstructionModels: models,
		},
	})
}

func codexOptionsFor(requested string) cliproxyexecutor.Options {
	if requested == "" {
		return cliproxyexecutor.Options{}
	}
	return cliproxyexecutor.Options{
		Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: requested},
	}
}

func instructionsOf(t *testing.T, doc *ojson.Doc) string {
	t.Helper()
	node := doc.Get("instructions")
	if !node.Exists() {
		return ""
	}
	return node.String()
}

// The isolated alias receives the operator instruction, placed first, with the
// client instruction preserved verbatim after it.
func TestCodexSystemInstructionInjectedForAlias(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"model":"gpt-6-luna","instructions":"client rules"}`))
	executor := newCodexJBExecutor([]string{"gpt-6-luna-jb"}, codexJBInstruction)

	if !executor.applySystemInstructionDoc(context.Background(), codexOptionsFor("gpt-6-luna-jb"), doc) {
		t.Fatal("alias did not receive the system instruction")
	}
	want := codexJBInstruction + "\n\nclient rules"
	if got := instructionsOf(t, doc); got != want {
		t.Fatalf("instructions = %q, want %q", got, want)
	}
}

func TestCodexSystemInstructionCreatedWhenAbsent(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"model":"gpt-6-luna"}`))
	executor := newCodexJBExecutor([]string{"gpt-6-luna-jb"}, codexJBInstruction)

	if !executor.applySystemInstructionDoc(context.Background(), codexOptionsFor("gpt-6-luna-jb"), doc) {
		t.Fatal("alias did not receive the system instruction")
	}
	if got := instructionsOf(t, doc); got != codexJBInstruction {
		t.Fatalf("instructions = %q, want the operator instruction", got)
	}
}

// The canonical model must stay byte-identical: this is the isolation guarantee.
func TestCodexSystemInstructionLeavesSiblingModelUntouched(t *testing.T) {
	const original = `{"model":"gpt-6-luna","instructions":"client rules"}`
	doc := ojson.NewDoc([]byte(original))
	executor := newCodexJBExecutor([]string{"gpt-6-luna-jb"}, codexJBInstruction)

	for _, requested := range []string{"gpt-6-luna", "gpt-6-astra", "gpt-6-luna-jbx", ""} {
		if executor.applySystemInstructionDoc(context.Background(), codexOptionsFor(requested), doc) {
			t.Fatalf("model %q was modified", requested)
		}
	}
	if got := instructionsOf(t, doc); got != "client rules" {
		t.Fatalf("sibling instructions changed to %q", got)
	}
}

func TestCodexSystemInstructionDisabledByConfig(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"model":"gpt-6-luna"}`))

	if newCodexJBExecutor(nil, codexJBInstruction).applySystemInstructionDoc(context.Background(), codexOptionsFor("gpt-6-luna-jb"), doc) {
		t.Fatal("injection ran without a configured model list")
	}
	if newCodexJBExecutor([]string{"gpt-6-luna-jb"}, "  ").applySystemInstructionDoc(context.Background(), codexOptionsFor("gpt-6-luna-jb"), doc) {
		t.Fatal("injection ran without an instruction")
	}
	if got := instructionsOf(t, doc); got != "" {
		t.Fatalf("instructions = %q, want empty", got)
	}
}

// A provider-prefixed alias must resolve to the same allow-list entry, and
// matching stays case-insensitive.
func TestCodexSystemInstructionMatchesPrefixedAlias(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"model":"gpt-6-luna"}`))
	executor := newCodexJBExecutor([]string{"GPT-6-Luna-JB"}, codexJBInstruction)

	if !executor.applySystemInstructionDoc(context.Background(), codexOptionsFor("codex/gpt-6-luna-jb"), doc) {
		t.Fatal("prefixed alias did not match")
	}
}

// Sanitizer: the file form wins, and the allow-list is trimmed and deduplicated.
func TestSanitizeCodexSystemInstruction(t *testing.T) {
	cfg := &config.Config{Codex: config.CodexConfig{
		SystemInstruction:       "inline",
		SystemInstructionModels: []string{" gpt-6-luna-jb ", "GPT-6-LUNA-JB", ""},
	}}
	cfg.SanitizeCodexSystemInstruction()
	if cfg.Codex.SystemInstruction != "inline" {
		t.Fatalf("instruction = %q", cfg.Codex.SystemInstruction)
	}
	if len(cfg.Codex.SystemInstructionModels) != 1 || cfg.Codex.SystemInstructionModels[0] != "gpt-6-luna-jb" {
		t.Fatalf("models = %#v", cfg.Codex.SystemInstructionModels)
	}
}
// End-to-end isolation: the operator instruction must reach the upstream
// `instructions` field for the fork alias only. The canonical model must send
// exactly what the client sent.
func TestCodexSystemInstructionReachesUpstreamOnlyForAlias(t *testing.T) {
	completed := `{"type":"response.completed","response":{"id":"r","model":"gpt-6-luna","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":3,"output_tokens":1}}}`
	requests := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Error(errRead)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		if _, errWrite := io.WriteString(w, "data: "+completed+"\n\n"); errWrite != nil {
			t.Error(errWrite)
		}
	}))
	t.Cleanup(server.Close)

	executor := NewCodexExecutor(&config.Config{Codex: config.CodexConfig{
		SystemInstruction:       codexJBInstruction,
		SystemInstructionModels: []string{"gpt-6-luna-jb"},
	}})
	auth := codexOAuthTestAuth(server.URL)
	auth.ID = "codex-jb-isolation-test"

	run := func(requested string) string {
		payload := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"Hi"}]}`
		req := cliproxyexecutor.Request{Model: "gpt-6-luna", Payload: []byte(payload)}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Stream:       false,
			Metadata:     map[string]any{cliproxyexecutor.RequestedModelMetadataKey: requested},
		}
		if _, errExec := executor.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute(%s): %v", requested, errExec)
		}
		return string(<-requests)
	}

	aliasBody := run("gpt-6-luna-jb")
	if !strings.Contains(aliasBody, codexJBInstruction) {
		t.Fatalf("alias request missing the operator instruction; body=%s", aliasBody)
	}

	canonicalBody := run("gpt-6-luna")
	if strings.Contains(canonicalBody, codexJBInstruction) {
		t.Fatalf("canonical model received the operator instruction; body=%s", canonicalBody)
	}
}
