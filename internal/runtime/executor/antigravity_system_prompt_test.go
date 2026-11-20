package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestRelocateAntigravityClientSystemPrompt(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"request":{"systemInstruction":{"role":"system","parts":[{"text":"client system"}]},"contents":[{"role":"user","parts":[{"text":"question"}]}]}}`))
	if !relocateAntigravityClientSystemPrompt(doc, sdktranslator.FormatOpenAI, "gemini-3.8-flash-high") {
		t.Fatal("expected initial client system prompt to move")
	}
	if doc.Get("request.systemInstruction").Exists() {
		t.Fatal("client system prompt remained in systemInstruction")
	}
	parts := doc.Get("request.contents.0.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != "client system" || parts[1].Get("text").String() != "question" {
		t.Fatalf("first user parts = %s", doc.Get("request.contents.0").Raw)
	}
}

func TestRelocateAntigravityClientSystemPromptAddsUserTurnWhenAbsent(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"request":{"systemInstruction":{"parts":[{"text":"client system"}]},"contents":[{"role":"model","parts":[{"text":"prior answer"}]}]}}`))
	if !relocateAntigravityClientSystemPrompt(doc, sdktranslator.FormatOpenAI, "gemini-3.8-flash") {
		t.Fatal("expected client system prompt to move")
	}
	if doc.Get("request.systemInstruction").Exists() {
		t.Fatal("client system prompt remained in systemInstruction")
	}
	if doc.Get("request.contents.0.role").String() != "user" || doc.Get("request.contents.0.parts.0.text").String() != "client system" || doc.Get("request.contents.1.role").String() != "model" {
		t.Fatalf("contents order = %s", doc.Get("request.contents").Raw)
	}
}

func TestRelocateAntigravityClientSystemPromptSkipsOtherFormatsAndClaudeModels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format sdktranslator.Format
		model  string
	}{
		{name: "responses", format: sdktranslator.FormatOpenAIResponse, model: "gemini-3.8-flash-high"},
		{name: "claude", format: sdktranslator.FormatOpenAI, model: "claude-sonnet-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDoc([]byte(`{"request":{"systemInstruction":{"parts":[{"text":"client system"}]},"contents":[{"role":"user","parts":[{"text":"question"}]}]}}`))
			if relocateAntigravityClientSystemPrompt(doc, tc.format, tc.model) {
				t.Fatal("unexpected relocation")
			}
			if !doc.Get("request.systemInstruction").Exists() {
				t.Fatal("systemInstruction changed for excluded request")
			}
		})
	}
}
