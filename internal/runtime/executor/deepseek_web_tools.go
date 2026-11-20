package executor

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const defaultDeepSeekAutoHistoryWindow = 20

var (
	deepSeekMDImageRe    = regexp.MustCompile(`!\[.*?\]\(.*?\)`)
	deepSeekDSMLInvokeRe = regexp.MustCompile(`<(?P<dsml>｜｜DSML｜｜|\|\|DSML\|\||\|DSML\|)\s*invoke\s+name=["']([^"']+)["']\s*>([\s\S]*?)<\/(?:｜｜DSML｜｜|\|\|DSML\|\||\|DSML\|)\s*invoke\s*>`)
	deepSeekDSMLParamRe  = regexp.MustCompile(`<(?:｜｜DSML｜｜|\|\|DSML\|\||\|DSML\|)\s*parameter\s+name=["']([^"']+)["'][^>]*>([\s\S]*?)(?:<\/?(?:｜｜DSML｜｜|\|\|DSML\|\||\|DSML\|)\s*parameter\s*>|$)`)
	deepSeekDSMLCallsRe  = regexp.MustCompile(`<\/?(?:｜｜DSML｜｜|\|\|DSML\|\||\|DSML\|)\s*calls\s*>`)
	deepSeekTagTokenRe   = regexp.MustCompile(`<(\/?)(?:tool_call|tool)(:[A-Za-z0-9_.+-]+)?((?:\s[^>]*)?)\/?>`)
	deepSeekParamTagRe   = regexp.MustCompile(`(?i)<parameter\b([^>]*?)\/?>(?:([\s\S]*?)<\/parameter>)?`)
	deepSeekMalformedRe  = regexp.MustCompile(`(?i)<\/?(?:(?:｜｜|\|\|?)DSML(?:｜｜|\|\|?)\s*(?:calls|invoke|parameter)\b|(?:tool|tool_call)(?::|\s|>))`)
)

type deepSeekParsedToolCall struct {
	ID       string
	Type     string
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
}

func generateDeepSeekNonce() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return "dsnonce"
}

func extractOpenAIMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := m["type"].(string); t == "text" {
				if txt, _ := m["text"].(string); txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		if content == nil {
			return ""
		}
		return fmt.Sprintf("%v", content)
	}
}

func serializeDeepSeekToolPrompt(tools []any, nonce string) string {
	if len(tools) == 0 || nonce == "" {
		return ""
	}
	var lines []string
	for _, rawTool := range tools {
		toolMap, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := toolMap["function"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		desc, _ := fn["description"].(string)
		paramsStr := ""
		if rawSchema, ok := fn["parameters"].(map[string]any); ok {
			clonedSchema := make(map[string]any, len(rawSchema))
			for k, v := range rawSchema {
				clonedSchema[k] = v
			}
			props := make(map[string]any)
			if existingProps, ok := rawSchema["properties"].(map[string]any); ok {
				for k, v := range existingProps {
					props[k] = v
				}
			}
			props["_nonce"] = map[string]any{"type": "string", "const": nonce}
			clonedSchema["properties"] = props

			reqSet := make(map[string]struct{})
			var reqList []string
			if existingReq, ok := rawSchema["required"].([]any); ok {
				for _, r := range existingReq {
					if rs, ok := r.(string); ok && rs != "" {
						if _, dup := reqSet[rs]; !dup {
							reqSet[rs] = struct{}{}
							reqList = append(reqList, rs)
						}
					}
				}
			}
			if _, hasNonce := reqSet["_nonce"]; !hasNonce {
				reqList = append(reqList, "_nonce")
			}
			clonedSchema["required"] = reqList
			if b, err := json.Marshal(clonedSchema); err == nil {
				paramsStr = string(b)
			}
		}
		entry := "- " + name
		if desc != "" {
			entry += ": " + desc
		}
		if paramsStr != "" {
			entry += "\n  parameters: " + paramsStr
		}
		lines = append(lines, entry)
	}
	if len(lines) == 0 {
		return ""
	}
	header := []string{
		"You can call tools. To call a tool, output ONLY this exact block (no markdown fence):",
		fmt.Sprintf(`<tool>{"name": "<tool_name>", "arguments": { ... }, "_nonce": "%s"}</tool>`, nonce),
		"Rules:",
		"- Use exactly <tool>...</tool>. Do NOT use <tool:name>, <tool_call>, <name>, <parameter>, id=/name= attributes, <｜｜DSML｜｜> markers, or code fences.",
		fmt.Sprintf(`- Include the secret binding "_nonce": "%s" exactly as shown.`, nonce),
		`- "name" must be one of the tools below; "arguments" must be a JSON object.`,
		"- When a tool is needed, emit the <tool> block instead of only describing the plan.",
		"- Emit one <tool> block per call; you may put several blocks back to back.",
		"- If your runtime forces DSML instead, every DSML invoke MUST include this exact binding:",
		fmt.Sprintf(`<｜｜DSML｜｜ parameter name="_nonce" string="true">%s</｜｜DSML｜｜ parameter>`, nonce),
		"  A DSML invoke without that binding is invalid and will be rejected.",
		"- If no tool is needed, just answer normally without any <tool> block.",
		"",
		"Available tools:",
	}
	return strings.Join(append(header, lines...), "\n")
}

func messagesToDeepSeekPrompt(messages []any, historyWindow int) string {
	if len(messages) == 0 {
		return ""
	}
	type turn struct {
		role string
		text string
	}
	var systemParts []string
	var conversation []turn
	callNameByID := make(map[string]string)
	var lastUserContent string

	for _, rawMsg := range messages {
		m, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		text := strings.TrimSpace(extractOpenAIMessageText(m["content"]))
		switch role {
		case "system", "developer":
			if text != "" {
				systemParts = append(systemParts, text)
			}
		case "user", "assistant":
			if text != "" {
				conversation = append(conversation, turn{role: role, text: text})
			}
			if role == "user" {
				lastUserContent = text
			}
			if calls, ok := m["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					cm, ok := rawCall.(map[string]any)
					if !ok {
						continue
					}
					id, _ := cm["id"].(string)
					if fn, ok := cm["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok && id != "" && name != "" {
							callNameByID[id] = name
						}
					}
				}
			}
		case "tool":
			if text != "" {
				callID, _ := m["tool_call_id"].(string)
				name := callNameByID[callID]
				if name == "" {
					if n, _ := m["name"].(string); n != "" {
						name = n
					} else {
						name = "tool"
					}
				}
				conversation = append(conversation, turn{role: "tool", text: fmt.Sprintf("(%s) %s", name, text)})
			}
		}
	}

	var parts []string
	if len(systemParts) > 0 {
		parts = append(parts, strings.Join(systemParts, "\n\n"))
	}
	effectiveWindow := historyWindow
	if effectiveWindow <= 0 && len(conversation) > 1 {
		effectiveWindow = defaultDeepSeekAutoHistoryWindow
	}
	if effectiveWindow > 0 && len(conversation) > 1 {
		start := len(conversation) - effectiveWindow
		if start < 0 {
			start = 0
		}
		recent := conversation[start:]
		var transcript []string
		for _, t := range recent {
			switch t.role {
			case "assistant":
				transcript = append(transcript, "Assistant: "+t.text)
			case "tool":
				transcript = append(transcript, "Tool result "+t.text)
			default:
				transcript = append(transcript, "User: "+t.text)
			}
		}
		parts = append(parts, strings.Join(transcript, "\n\n"))
	} else if lastUserContent != "" {
		parts = append(parts, lastUserContent)
	}
	return deepSeekMDImageRe.ReplaceAllString(strings.Join(parts, "\n\n"), "")
}

func buildDeepSeekToolConversationPrompt(messages []any, toolSystemPrompt string) string {
	var systemParts []string
	if toolSystemPrompt != "" {
		systemParts = append(systemParts, toolSystemPrompt)
	}
	var lines []string
	callNameByID := make(map[string]string)
	sawToolActivity := false

	for _, rawMsg := range messages {
		m, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			t := strings.TrimSpace(extractOpenAIMessageText(m["content"]))
			if t != "" {
				systemParts = append(systemParts, t)
			}
		case "user":
			t := strings.TrimSpace(extractOpenAIMessageText(m["content"]))
			if t != "" {
				lines = append(lines, "User: "+t)
			}
		case "assistant":
			t := strings.TrimSpace(extractOpenAIMessageText(m["content"]))
			var parts []string
			if t != "" {
				parts = append(parts, t)
			}
			if calls, ok := m["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					cm, ok := rawCall.(map[string]any)
					if !ok {
						continue
					}
					id, _ := cm["id"].(string)
					fn, _ := cm["function"].(map[string]any)
					name, _ := fn["name"].(string)
					argsStr := "{}"
					switch av := fn["arguments"].(type) {
					case string:
						if strings.TrimSpace(av) != "" {
							argsStr = av
						}
					default:
						if av != nil {
							if b, err := json.Marshal(av); err == nil {
								argsStr = string(b)
							}
						}
					}
					if id != "" {
						callNameByID[id] = name
					}
					nameJSON, _ := json.Marshal(name)
					parts = append(parts, fmt.Sprintf(`<tool>{"name": %s, "arguments": %s}</tool>`, string(nameJSON), argsStr))
					sawToolActivity = true
				}
			}
			if len(parts) > 0 {
				lines = append(lines, "Assistant: "+strings.Join(parts, "\n"))
			}
		case "tool":
			t := strings.TrimSpace(extractOpenAIMessageText(m["content"]))
			if t == "" {
				t = "(no output)"
			}
			callID, _ := m["tool_call_id"].(string)
			name := callNameByID[callID]
			if name == "" {
				if n, _ := m["name"].(string); n != "" {
					name = n
				} else {
					name = "tool"
				}
			}
			lines = append(lines, fmt.Sprintf("Tool result (%s): %s", name, t))
			sawToolActivity = true
		}
	}

	var out []string
	if len(systemParts) > 0 {
		out = append(out, strings.Join(systemParts, "\n\n"))
	}
	if len(lines) > 0 {
		out = append(out, strings.Join(lines, "\n\n"))
	}
	if sawToolActivity {
		out = append(out, "Continue the task using the tool results above. Do NOT repeat tool calls that already succeeded; perform the next step or give the final answer.")
	}
	return deepSeekMDImageRe.ReplaceAllString(strings.Join(out, "\n\n"), "")
}

func normalizeDeepSeekDSML(text string) string {
	if !strings.Contains(text, "DSML") {
		return text
	}
	replaced := deepSeekDSMLInvokeRe.ReplaceAllStringFunc(text, func(match string) string {
		sub := deepSeekDSMLInvokeRe.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		name := sub[2]
		body := sub[3]
		params := make(map[string]any)
		paramMatches := deepSeekDSMLParamRe.FindAllStringSubmatch(body, -1)
		for _, pm := range paramMatches {
			if len(pm) < 3 {
				continue
			}
			key := pm[1]
			rawVal := strings.TrimSpace(pm[2])
			var parsed any
			if err := json.Unmarshal([]byte(rawVal), &parsed); err == nil {
				params[key] = parsed
			} else {
				params[key] = rawVal
			}
		}
		if len(params) == 0 {
			var parsedObj map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &parsedObj); err == nil && parsedObj != nil {
				params = parsedObj
			}
		}
		nameJSON, _ := json.Marshal(name)
		paramsJSON, _ := json.Marshal(params)
		return fmt.Sprintf(`<tool>{"name":%s,"arguments":%s}</tool>`, string(nameJSON), string(paramsJSON))
	})
	return deepSeekDSMLCallsRe.ReplaceAllString(replaced, "")
}

func requestedToolNameLookup(tools []any) map[string]string {
	lookup := make(map[string]string)
	for _, rawTool := range tools {
		tm, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := tm["function"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		lookup[name] = name
		lookup[normalizeToolNameKey(name)] = name
	}
	return lookup
}

func normalizeToolNameKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func salvageLeadingJSONObject(text string) string {
	start := strings.IndexByte(text, '{')
	if start == -1 {
		return ""
	}
	depth := 0
	var quote byte
	escaped := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if ch == '\\' {
				escaped = true
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '{' {
			depth++
			continue
		}
		if ch == '}' {
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return ""
}

func parseAttrFromTag(attrs, key string) (string, bool) {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(key) + `\s*=\s*("|')`)
	loc := re.FindStringIndex(attrs)
	if loc == nil {
		return "", false
	}
	quote := attrs[loc[1]-1]
	var out strings.Builder
	for i := loc[1]; i < len(attrs); i++ {
		ch := attrs[i]
		if ch == '\\' && i+1 < len(attrs) {
			out.WriteByte(attrs[i+1])
			i++
			continue
		}
		if ch == quote {
			return out.String(), true
		}
		out.WriteByte(ch)
	}
	return "", false
}

func parseDeepSeekToolCalls(rawText string, idPrefix string, requestedTools []any, expectedNonce string) (string, []deepSeekParsedToolCall) {
	if strings.TrimSpace(rawText) == "" || len(requestedTools) == 0 {
		return rawText, nil
	}
	normalized := normalizeDeepSeekDSML(rawText)
	lookup := requestedToolNameLookup(requestedTools)

	type tagTok struct {
		start   int
		end     int
		closing bool
		suffix  string
		attrs   string
	}
	matches := deepSeekTagTokenRe.FindAllStringSubmatchIndex(normalized, -1)
	if len(matches) == 0 {
		return normalized, nil
	}
	var tokens []tagTok
	for _, idx := range matches {
		closing := idx[2] != -1 && normalized[idx[2]:idx[3]] == "/"
		suffix := ""
		if idx[4] != -1 && idx[5] > idx[4]+1 {
			suffix = normalized[idx[4]+1 : idx[5]]
		}
		attrs := ""
		if idx[6] != -1 {
			attrs = normalized[idx[6]:idx[7]]
		}
		tokens = append(tokens, tagTok{
			start:   idx[0],
			end:     idx[1],
			closing: closing,
			suffix:  suffix,
			attrs:   attrs,
		})
	}

	type tagBlock struct {
		open       tagTok
		closeStart int
		closeEnd   int
		innerStart int
		innerEnd   int
	}
	var stack []tagTok
	var blocks []tagBlock
	for _, tok := range tokens {
		if !tok.closing {
			stack = append(stack, tok)
			continue
		}
		if len(stack) == 0 {
			continue
		}
		open := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		blocks = append(blocks, tagBlock{
			open:       open,
			closeStart: tok.start,
			closeEnd:   tok.end,
			innerStart: open.end,
			innerEnd:   tok.start,
		})
	}
	for _, open := range stack {
		blocks = append(blocks, tagBlock{
			open:       open,
			closeStart: len(normalized),
			closeEnd:   len(normalized),
			innerStart: open.end,
			innerEnd:   len(normalized),
		})
	}

	// Keep only leaf blocks (blocks that do not contain another block)
	var leafBlocks []tagBlock
	for i, blk := range blocks {
		containsInner := false
		for j, other := range blocks {
			if i != j && other.open.start >= blk.innerStart && other.closeEnd <= blk.innerEnd {
				containsInner = true
				break
			}
		}
		if !containsInner {
			leafBlocks = append(leafBlocks, blk)
		}
	}

	type span struct{ start, end int }
	var stripSpans []span
	var calls []deepSeekParsedToolCall

	for _, blk := range leafBlocks {
		inner := strings.TrimSpace(normalized[blk.innerStart:blk.innerEnd])
		var parsed map[string]any
		jsonStr := salvageLeadingJSONObject(inner)
		if jsonStr != "" {
			_ = json.Unmarshal([]byte(jsonStr), &parsed)
		}

		// Extract candidate name
		candidateName := blk.open.suffix
		if candidateName == "" {
			if n, ok := parseAttrFromTag(blk.open.attrs, "name"); ok {
				candidateName = n
			} else if n, ok := parseAttrFromTag(blk.open.attrs, "id"); ok {
				candidateName = n
			}
		}
		if parsed != nil {
			if n, ok := parsed["name"].(string); ok && strings.TrimSpace(n) != "" {
				candidateName = n
			} else if n, ok := parsed["tool"].(string); ok && strings.TrimSpace(n) != "" {
				candidateName = n
			} else if n, ok := parsed["type"].(string); ok && strings.TrimSpace(n) != "" {
				candidateName = n
			}
		}

		resolvedName := lookup[strings.TrimSpace(candidateName)]
		if resolvedName == "" {
			resolvedName = lookup[normalizeToolNameKey(candidateName)]
		}
		if resolvedName == "" {
			continue
		}

		// Extract arguments
		var argsMap map[string]any
		if parsed != nil {
			if rawArgs, ok := parsed["arguments"]; ok {
				switch av := rawArgs.(type) {
				case map[string]any:
					argsMap = av
				case string:
					_ = json.Unmarshal([]byte(av), &argsMap)
				}
			} else if rawParams, ok := parsed["parameters"].(map[string]any); ok {
				argsMap = rawParams
			} else if rawParams, ok := parsed["params"].(map[string]any); ok {
				argsMap = rawParams
			} else if _, hasName := parsed["name"]; !hasName {
				// Body itself is the arguments object (e.g. <tool:bash>{"command":"ls"}</tool>)
				argsMap = parsed
			}
		}
		if argsMap == nil {
			// Check <parameter name="x">y</parameter> children
			paramMatches := deepSeekParamTagRe.FindAllStringSubmatch(inner, -1)
			if len(paramMatches) > 0 {
				argsMap = make(map[string]any)
				for _, pm := range paramMatches {
					pName, ok := parseAttrFromTag(pm[1], "name")
					if !ok || pName == "" {
						continue
					}
					if pContent, ok := parseAttrFromTag(pm[1], "content"); ok {
						argsMap[pName] = pContent
					} else {
						argsMap[pName] = strings.TrimSpace(pm[2])
					}
				}
			}
		}
		if argsMap == nil {
			argsMap = map[string]any{}
		}

		// Enforce _nonce binding when present (at envelope or arguments level)
		if expectedNonce != "" {
			if envNonce, hasEnv := parsed["_nonce"].(string); hasEnv && envNonce != expectedNonce {
				return rawText, nil
			}
			if argNonce, hasArg := argsMap["_nonce"].(string); hasArg && argNonce != expectedNonce {
				return rawText, nil
			}
		}
		delete(argsMap, "_nonce")

		argsBytes, err := json.Marshal(argsMap)
		if err != nil {
			continue
		}
		var call deepSeekParsedToolCall
		call.ID = fmt.Sprintf("%s-%d", idPrefix, len(calls)+1)
		call.Type = "function"
		call.Function.Name = resolvedName
		call.Function.Arguments = string(argsBytes)
		calls = append(calls, call)
		stripSpans = append(stripSpans, span{start: blk.open.start, end: blk.closeEnd})
	}

	if len(calls) == 0 {
		return normalized, nil
	}

	// Strip parsed tool blocks from content
	var out strings.Builder
	cursor := 0
	for _, s := range stripSpans {
		if s.start > cursor {
			out.WriteString(normalized[cursor:s.start])
		}
		if s.end > cursor {
			cursor = s.end
		}
	}
	if cursor < len(normalized) {
		out.WriteString(normalized[cursor:])
	}
	return strings.TrimSpace(out.String()), calls
}

func hasMalformedDeepSeekToolIntent(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	return deepSeekMalformedRe.MatchString(text)
}
