package executor

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// relocateAntigravityClientSystemPrompt moves the initial OpenAI client system
// instruction to the first user turn. Operator-injected systemInstruction is
// added later and stays separate. Mid-session messages are not modified.
func relocateAntigravityClientSystemPrompt(doc *ojson.Doc, source sdktranslator.Format, model string) bool {
	if doc == nil || source != sdktranslator.FormatOpenAI || strings.Contains(strings.ToLower(model), "claude") {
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
		moved = append(moved, []byte(part.Raw))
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
