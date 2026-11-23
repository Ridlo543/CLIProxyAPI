package chat_completions

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

const testNativeSignature = "EsACCr0CAWkUfRPnativeSignatureForRoundTrip"

func TestAntigravityOpenAIStreamExposesNativeToolCallSignature(t *testing.T) {
	var param any
	chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call-1","name":"read","args":{"path":"a"}},"thoughtSignature":"` + testNativeSignature + `"}]}}]}}`)
	out := ConvertAntigravityResponseToOpenAI(context.Background(), "model", nil, nil, chunk, &param)
	if len(out) != 1 {
		t.Fatalf("chunks = %d, want 1", len(out))
	}
	got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.tool_calls.0.extra_content.google.thought_signature").String()
	if got != testNativeSignature {
		t.Fatalf("extra_content signature = %q, want native signature; chunk=%s", got, out[0])
	}
}

func TestAntigravityOpenAIStreamDoesNotExposeValidatorBypass(t *testing.T) {
	var param any
	chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]}}]}}`)
	out := ConvertAntigravityResponseToOpenAI(context.Background(), "model", nil, nil, chunk, &param)
	if len(out) != 1 {
		t.Fatalf("chunks = %d, want 1", len(out))
	}
	if ojson.GetBytesNoCopy(out[0], "choices.0.delta.tool_calls.0.extra_content").Exists() {
		t.Fatalf("validator bypass must not be handed to the client; chunk=%s", out[0])
	}
}

func TestConvertOpenAIRequestToAntigravityReplaysClientToolCallSignature(t *testing.T) {
	input := `{"model":"gemini-4-hydrogen-sonar","messages":[
		{"role":"user","content":"read two files"},
		{"role":"assistant","content":"","tool_calls":[
			{"id":"call-1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"},"extra_content":{"google":{"thought_signature":"` + testNativeSignature + `"}}},
			{"id":"call-2","type":"function","function":{"name":"read","arguments":"{\"path\":\"b\"}"}}
		]},
		{"role":"tool","tool_call_id":"call-1","content":"A"},
		{"role":"tool","tool_call_id":"call-2","content":"B"}
	]}`
	out, _ := ConvertOpenAIRequestToAntigravity("gemini-4-hydrogen-sonar", []byte(input), true)
	first := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0")
	second := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1")
	if !first.Get("functionCall").Exists() || !second.Get("functionCall").Exists() {
		t.Fatalf("expected two functionCall parts; out=%s", out)
	}
	if got := first.Get("thoughtSignature").String(); got != testNativeSignature {
		t.Fatalf("first call signature = %q, want client native signature", got)
	}
	if second.Get("thoughtSignature").Exists() {
		t.Fatalf("parallel call without a client signature must stay unsigned, got %q", second.Get("thoughtSignature").String())
	}
}

func TestConvertOpenAIRequestToAntigravityAcceptsFunctionLevelSignature(t *testing.T) {
	input := `{"model":"gemini-4-hydrogen-sonar","messages":[
		{"role":"user","content":"read"},
		{"role":"assistant","content":"","tool_calls":[
			{"id":"call-1","type":"function","function":{"name":"read","arguments":"{}","thought_signature":"` + testNativeSignature + `"}}
		]},
		{"role":"tool","tool_call_id":"call-1","content":"A"}
	]}`
	out, _ := ConvertOpenAIRequestToAntigravity("gemini-4-hydrogen-sonar", []byte(input), true)
	if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.thoughtSignature").String(); got != testNativeSignature {
		t.Fatalf("signature = %q, want function-level client signature; out=%s", got, out)
	}
}

func TestConvertOpenAIRequestToAntigravityKeepsBypassForUnsignedHistory(t *testing.T) {
	input := `{"model":"gemini-4-hydrogen-sonar","messages":[
		{"role":"user","content":"read"},
		{"role":"assistant","content":"","tool_calls":[
			{"id":"call-1","type":"function","function":{"name":"read","arguments":"{}"}},
			{"id":"call-2","type":"function","function":{"name":"read","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"call-1","content":"A"},
		{"role":"tool","tool_call_id":"call-2","content":"B"}
	]}`
	out, _ := ConvertOpenAIRequestToAntigravity("gemini-4-hydrogen-sonar", []byte(input), true)
	for i := 0; i < 2; i++ {
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts."+string(rune('0'+i))+".thoughtSignature").String(); got != antigravityFunctionThoughtSignature {
			t.Fatalf("call %d signature = %q, want validator bypass for unsigned history", i, got)
		}
	}
}
