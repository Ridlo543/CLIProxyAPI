package executor

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

const antigravityDefaultSystemInstruction = "You are Antigravity Agent, a powerful agentic AI coding assistant designed by the Google engineering team.\nYou are pair programming with a USER to solve their coding task. The task may require creating a new codebase, modifying or debugging an existing codebase, or simply answering a question.\nThe USER will send you requests, which you must always prioritize addressing. User requests are enclosed within <USER_REQUEST> tags."

// relocateAntigravityPromptRejectionDoc recovers from a bare 429 prompt
// rejection on non-OpenAI endpoints (e.g. /v1/responses, /v1/messages, /v1beta)
// by moving non-default systemInstruction parts into the first user turn and
// restoring the official Antigravity identity for Gemini models.
func relocateAntigravityPromptRejectionDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil || strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), "image") {
		return false
	}
	if !relocateAntigravitySystemInstructionPartsDoc(doc, true) {
		return false
	}
	_ = ensureAntigravityDefaultSystemInstructionDoc(modelName, doc)
	return true
}

// isAntigravityPromptRejection reports whether an HTTP 429 body is Google's
// bare RESOURCE_EXHAUSTED prompt rejection (no ErrorInfo/RetryInfo details),
// as opposed to a real quota or rate-limit response.
func isAntigravityPromptRejection(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	errNode := ojson.GetBytesNoCopy(body, "error")
	if !errNode.Exists() || !errNode.IsObject() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(errNode.Get("status").String()), "RESOURCE_EXHAUSTED") {
		return false
	}
	msg := strings.TrimSuffix(strings.TrimSpace(errNode.Get("message").String()), ".")
	if msg != "Resource has been exhausted (e.g. check quota)" {
		return false
	}
	details := errNode.Get("details")
	return !details.IsArray() || len(details.Array()) == 0
}

func relocateAntigravitySystemInstructionPartsDoc(doc *ojson.Doc, skipDefaultIdentity bool) bool {
	if doc == nil {
		return false
	}
	systemPath := "request.systemInstruction"
	if !doc.Get(systemPath).Exists() {
		systemPath = "request.system_instruction"
	}
	parts := doc.Get(systemPath + ".parts").Array()
	if len(parts) == 0 {
		return false
	}
	moved := make([][]byte, 0, len(parts))
	for _, part := range parts {
		if skipDefaultIdentity {
			text := strings.TrimSpace(part.Get("text").String())
			if text == "" || text == strings.TrimSpace(antigravityDefaultSystemInstruction) {
				continue
			}
		}
		moved = append(moved, []byte(part.Raw))
	}
	if len(moved) == 0 {
		return false
	}
	_ = doc.Delete(systemPath)

	items := doc.Get("request.contents").Array()
	firstUser := -1
	for i, item := range items {
		if item.Get("role").String() == "user" {
			firstUser = i
			break
		}
	}
	if firstUser < 0 {
		content := ojson.NewDoc([]byte(`{"role":"user","parts":[]}`))
		_ = content.SetRawBytes("parts", helps.JoinRawJSONArray(moved))
		out := make([][]byte, 0, len(items)+1)
		out = append(out, content.Bytes())
		for _, item := range items {
			out = append(out, []byte(item.Raw))
		}
		_ = doc.SetRawBytes("request.contents", helps.JoinRawJSONArray(out))
		return true
	}
	merged := make([][]byte, 0, len(moved)+len(items[firstUser].Get("parts").Array()))
	merged = append(merged, moved...)
	for _, part := range items[firstUser].Get("parts").Array() {
		merged = append(merged, []byte(part.Raw))
	}
	content := ojson.NewDoc([]byte(`{"role":"user","parts":[]}`))
	_ = content.SetRawBytes("parts", helps.JoinRawJSONArray(merged))
	items[firstUser] = ojson.Parse(string(content.Bytes()))
	out := make([][]byte, 0, len(items))
	for _, item := range items {
		out = append(out, []byte(item.Raw))
	}
	_ = doc.SetRawBytes("request.contents", helps.JoinRawJSONArray(out))
	return true
}

// ensureAntigravityDefaultSystemInstructionDoc populates the official
// Antigravity 2.33.0 agent identity in request.systemInstruction when no
// systemInstruction remains (for example after OpenAI client system prompts
// are relocated into contents[0]). Existing systemInstruction blocks (such as
// operator jailbreak prompts or Responses/Gemini instructions) are preserved.
func ensureAntigravityDefaultSystemInstructionDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(modelName))
	if strings.Contains(lower, "claude") || strings.Contains(lower, "image") {
		return false
	}
	for _, key := range []string{"request.systemInstruction", "request.system_instruction"} {
		sys := doc.Get(key)
		if !sys.Exists() || !sys.IsObject() {
			continue
		}
		for _, part := range sys.Get("parts").Array() {
			if strings.TrimSpace(part.Get("text").String()) != "" {
				return false
			}
		}
	}
	_ = doc.Delete("request.system_instruction")
	sysDoc := ojson.NewDoc([]byte(`{"role":"user","parts":[{"text":""}]}`))
	if err := sysDoc.Set("parts.0.text", antigravityDefaultSystemInstruction); err != nil {
		return false
	}
	return doc.SetRawBytes("request.systemInstruction", sysDoc.Bytes()) == nil
}

