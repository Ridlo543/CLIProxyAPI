package executor

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func decodeDecisionInputBlocks(t *testing.T, raw json.RawMessage) []decisionInputBlock {
	t.Helper()
	var blocks []decisionInputBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		t.Fatalf("unmarshal decision input blocks: %v (raw=%s)", err, string(raw))
	}
	return blocks
}

func TestBuildGeminiDecisionRequestExpandsRouterQuestionShapes(t *testing.T) {
	payload := []byte(`{
		"model": "gemini-decision-1",
		"state": "  The blue mug arrived cracked.  ",
		"questions": {
			"damaged": {"type": "noul", "instructions": "Did it arrive damaged?"},
			"testable": {"type": "boolean", "prompt": "Is the claim testable?"},
			"queue": {"type": "choice", "prompt": "Which queue?", "options": ["Billing", "Replacements"]},
			"severity": {"type": "score", "prompt": "How severe?", "options": ["Cosmetic", "Blocked"]}
		}
	}`)

	built, legends, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
	if err != nil {
		t.Fatalf("buildGeminiDecisionRequest: %v", err)
	}
	var inputStr string
	if err := json.Unmarshal(built.Input, &inputStr); err != nil {
		t.Fatalf("expected string input for text-only request, got %s (%v)", string(built.Input), err)
	}
	if inputStr != "The blue mug arrived cracked." {
		t.Fatalf("input = %q, want trimmed state text", inputStr)
	}
	if built.Model != "gemini-decision-1" {
		t.Fatalf("model = %q", built.Model)
	}
	if got := built.Questions["damaged"]; got.Type != "noul" || got.Instructions != "Did it arrive damaged?" {
		t.Fatalf("damaged question = %+v", got)
	}
	if got := built.Questions["testable"]; got.Type != "noul" || got.Instructions != "Is the claim testable?" {
		t.Fatalf("boolean question must normalize to noul, got %+v", got)
	}
	choice := built.Questions["queue"]
	if choice.Type != "choice" {
		t.Fatalf("queue type = %q, want choice", choice.Type)
	}
	var criteria map[string]string
	if err := json.Unmarshal(choice.Criteria, &criteria); err != nil {
		t.Fatalf("choice criteria: %v", err)
	}
	if len(criteria) != 2 || criteria["option_1"] != "Billing" || criteria["option_2"] != "Replacements" {
		t.Fatalf("choice criteria = %#v", criteria)
	}
	if got := legends["queue"]; got["option_2"] != "Replacements" {
		t.Fatalf("queue legend = %#v", got)
	}
	score := built.Questions["severity"]
	if score.Type != "score" {
		t.Fatalf("severity type = %q, want score", score.Type)
	}
	var levels []string
	if err := json.Unmarshal(score.Criteria, &levels); err != nil {
		t.Fatalf("score criteria: %v", err)
	}
	if len(levels) != 2 || levels[0] != "Cosmetic" || levels[1] != "Blocked" {
		t.Fatalf("score levels = %#v", levels)
	}
}

func TestBuildGeminiDecisionRequestMultimodalFormats(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nfake-png-bytes"))
	jpgB64 := base64.StdEncoding.EncodeToString([]byte("\xFF\xD8\xFF\xE0fake-jpg-bytes"))
	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 fake-pdf"))
	mp3B64 := base64.StdEncoding.EncodeToString([]byte("ID3fake-mp3"))
	mp4B64 := base64.StdEncoding.EncodeToString([]byte("\x00\x00\x00\x18ftypmp42fake-mp4"))

	t.Run("native Decisions API input blocks (text, image, audio, video, document)", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"input": [
				{"type": "text", "text": "Receipt check"},
				{"type": "image", "data": "` + pngB64 + `", "mime_type": "image/png", "resolution": "high"},
				{"type": "audio", "data": "` + mp3B64 + `", "mime_type": "audio/mpeg"},
				{"type": "video", "uri": "https://example.com/clip.mp4", "mime_type": "video/mp4", "resolution": "low"},
				{"type": "document", "data": "` + pdfB64 + `", "mime_type": "application/pdf"}
			],
			"questions": {"ok": {"type": "noul", "instructions": "Valid?"}}
		}`)
		built, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		blocks := decodeDecisionInputBlocks(t, built.Input)
		if len(blocks) != 5 {
			t.Fatalf("got %d blocks, want 5", len(blocks))
		}
		if blocks[0].Type != "text" || blocks[0].Text != "Receipt check" {
			t.Fatalf("block[0] = %+v", blocks[0])
		}
		if blocks[1].Type != "image" || blocks[1].Data != pngB64 || blocks[1].MimeType != "image/png" || blocks[1].Resolution != "high" {
			t.Fatalf("block[1] = %+v", blocks[1])
		}
		if blocks[2].Type != "audio" || blocks[2].Data != mp3B64 || blocks[2].MimeType != "audio/mpeg" {
			t.Fatalf("block[2] = %+v", blocks[2])
		}
		if blocks[3].Type != "video" || blocks[3].URI != "https://example.com/clip.mp4" || blocks[3].Resolution != "low" {
			t.Fatalf("block[3] = %+v", blocks[3])
		}
		if blocks[4].Type != "document" || blocks[4].Data != pdfB64 || blocks[4].MimeType != "application/pdf" {
			t.Fatalf("block[4] = %+v", blocks[4])
		}
	})

	t.Run("OpenAI image_url inside state array", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"state": [
				{"type": "text", "text": "Check receipt"},
				{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,` + jpgB64 + `", "detail": "high"}}
			],
			"questions": {"total_514": {"type": "noul", "instructions": "Is total 514?"}}
		}`)
		built, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		blocks := decodeDecisionInputBlocks(t, built.Input)
		if len(blocks) != 2 {
			t.Fatalf("got %d blocks, want 2", len(blocks))
		}
		if blocks[1].Type != "image" || blocks[1].MimeType != "image/jpeg" || blocks[1].Data != jpgB64 || blocks[1].Resolution != "high" {
			t.Fatalf("image block = %+v", blocks[1])
		}
	})

	t.Run("top-level images array and image base64 field alongside state", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"state": "Check receipt",
			"images": ["data:image/png;base64,` + pngB64 + `"],
			"image": "` + jpgB64 + `",
			"questions": {"total_514": {"type": "noul", "instructions": "Is total 514?"}}
		}`)
		built, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		blocks := decodeDecisionInputBlocks(t, built.Input)
		if len(blocks) != 3 {
			t.Fatalf("got %d blocks, want 3", len(blocks))
		}
		if blocks[0].Type != "text" || blocks[0].Text != "Check receipt" {
			t.Fatalf("block[0] = %+v", blocks[0])
		}
		if blocks[1].Type != "image" || blocks[1].MimeType != "image/png" || blocks[1].Data != pngB64 {
			t.Fatalf("block[1] = %+v", blocks[1])
		}
		if blocks[2].Type != "image" || blocks[2].MimeType != "image/jpeg" || blocks[2].Data != jpgB64 {
			t.Fatalf("block[2] = %+v (expected magic-byte sniffed image/jpeg)", blocks[2])
		}
	})

	t.Run("Gemini contents/parts with inlineData (never flattened to text)", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"contents": [{
				"role": "user",
				"parts": [
					{"text": "Inspect receipt and video"},
					{"inlineData": {"mimeType": "image/png", "data": "` + pngB64 + `"}},
					{"inline_data": {"mime_type": "video/mp4", "data": "` + mp4B64 + `"}}
				]
			}],
			"questions": {"total_514": {"type": "noul", "instructions": "Is total 514?"}}
		}`)
		built, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		blocks := decodeDecisionInputBlocks(t, built.Input)
		if len(blocks) != 3 {
			t.Fatalf("got %d blocks, want 3", len(blocks))
		}
		if blocks[1].Type != "image" || blocks[1].Data != pngB64 || blocks[1].MimeType != "image/png" {
			t.Fatalf("block[1] = %+v", blocks[1])
		}
		if blocks[2].Type != "video" || blocks[2].Data != mp4B64 || blocks[2].MimeType != "video/mp4" {
			t.Fatalf("block[2] = %+v", blocks[2])
		}
	})

	t.Run("OpenAI messages with image_url and input_audio", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"messages": [{
				"role": "user",
				"content": [
					{"type": "text", "text": "Listen and look"},
					{"type": "image_url", "image_url": "https://example.com/receipt.jpg"},
					{"type": "input_audio", "input_audio": {"data": "` + mp3B64 + `", "format": "mp3"}}
				]
			}],
			"questions": {"ok": {"type": "noul", "instructions": "Matches?"}}
		}`)
		built, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		blocks := decodeDecisionInputBlocks(t, built.Input)
		if len(blocks) != 3 {
			t.Fatalf("got %d blocks, want 3", len(blocks))
		}
		if blocks[1].Type != "image" || blocks[1].URI != "https://example.com/receipt.jpg" {
			t.Fatalf("block[1] = %+v", blocks[1])
		}
		if blocks[2].Type != "audio" || blocks[2].Data != mp3B64 || blocks[2].MimeType != "audio/mpeg" {
			t.Fatalf("block[2] = %+v", blocks[2])
		}
	})

	t.Run("image-only request without text state", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"images": ["` + jpgB64 + `"],
			"questions": {"has_receipt": {"type": "noul", "instructions": "Is this a receipt?"}}
		}`)
		built, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		blocks := decodeDecisionInputBlocks(t, built.Input)
		if len(blocks) != 1 || blocks[0].Type != "image" || blocks[0].MimeType != "image/jpeg" {
			t.Fatalf("blocks = %+v", blocks)
		}
	})

	t.Run("rejects empty image block instead of silently dropping it", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-decision-1",
			"state": [{"type": "text", "text": "Check"}, {"type": "image"}],
			"questions": {"ok": {"type": "noul", "instructions": "Ok?"}}
		}`)
		_, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
		if err == nil {
			t.Fatal("expected error for empty image block")
		}
	})
}

func TestBuildGeminiDecisionRequestRejectsTextOnlyRequests(t *testing.T) {
	payload := []byte(`{"model":"gemini-decision-1","messages":[{"role":"user","content":"hi"}]}`)
	_, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
	if err == nil {
		t.Fatal("expected an error for a request without questions")
	}
	if !strings.Contains(err.Error(), "/v1/systemone") {
		t.Fatalf("error must name the supported endpoint, got %q", err.Error())
	}
}

func TestBuildGeminiDecisionRequestRejectsBadQuestionKeys(t *testing.T) {
	payload := []byte(`{"state":"x","questions":{"bad key":{"type":"noul","instructions":"?"}}}`)
	_, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
	if err == nil || !strings.Contains(err.Error(), "bad key") {
		t.Fatalf("expected key validation error, got %v", err)
	}
}

func TestBuildGeminiDecisionRequestRejectsUnsupportedType(t *testing.T) {
	payload := []byte(`{"state":"x","questions":{"q":{"type":"ranking","instructions":"Order these"}}}`)
	_, _, err := buildGeminiDecisionRequest("gemini-decision-1", payload)
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("expected unsupported type error, got %v", err)
	}
}

func TestNormalizeGeminiDecisionsResponseRestoresChoiceLabels(t *testing.T) {
	body := []byte(`{
		"answers": {
			"damaged": {"type": "noul", "noul": 0.93, "confidence": 0.93},
			"queue": {
				"type": "choice",
				"choice": "option_2",
				"confidence": 0.98,
				"probabilities": {"option_2": 0.98, "option_1": 0.02}
			}
		},
		"usage": {
			"total_tokens": 378,
			"total_input_tokens": 378,
			"total_output_tokens": 0,
			"input_tokens_by_modality": [
				{"modality": "text", "tokens": 120},
				{"modality": "image", "tokens": 258}
			]
		}
	}`)
	legends := map[string]map[string]string{
		"queue": {"option_1": "Billing", "option_2": "Replacements"},
	}

	out, usage, err := normalizeGeminiDecisionsResponse("gemini-decision-1", body, legends)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if usage.InputTokens != 378 || usage.OutputTokens != 0 || usage.TotalTokens != 378 {
		t.Fatalf("usage = %+v", usage)
	}
	if usage.TextInputTokens == nil || *usage.TextInputTokens != 120 {
		t.Fatalf("text input tokens = %v", usage.TextInputTokens)
	}
	if usage.ImageInputTokens == nil || *usage.ImageInputTokens != 258 {
		t.Fatalf("image input tokens = %v", usage.ImageInputTokens)
	}

	var decoded struct {
		Model   string                    `json:"model"`
		Object  string                    `json:"object"`
		Answers map[string]decisionAnswer `json:"answers"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decode normalized response: %v", err)
	}
	if decoded.Model != "gemini-decision-1" || decoded.Object != "decision" {
		t.Fatalf("envelope = %+v", decoded)
	}
	queue := decoded.Answers["queue"]
	if queue.Choice != "Replacements" {
		t.Fatalf("choice = %q, want the restored label", queue.Choice)
	}
	if _, ok := queue.Probabilities["Replacements"]; !ok {
		t.Fatalf("probabilities were not re-keyed: %#v", queue.Probabilities)
	}
	if _, ok := queue.Probabilities["option_2"]; ok {
		t.Fatalf("generated option key leaked into probabilities: %#v", queue.Probabilities)
	}
	if decoded.Answers["damaged"].Noul == nil || *decoded.Answers["damaged"].Noul != 0.93 {
		t.Fatalf("noul answer lost: %+v", decoded.Answers["damaged"])
	}
}

func TestNormalizeGeminiDecisionsResponseSurfacesUpstreamError(t *testing.T) {
	body := []byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"question instructions too long"}}`)
	_, _, err := normalizeGeminiDecisionsResponse("gemini-decision-1", body, nil)
	if err == nil || !strings.Contains(err.Error(), "question instructions too long") {
		t.Fatalf("expected upstream error message, got %v", err)
	}
}

func TestIsGeminiDecisionModel(t *testing.T) {
	cases := map[string]bool{
		"gemini-decision-1":        true,
		"gemini/gemini-decision-1": true,
		"GEMINI-DECISION-1":        true,
		"gemini-decision-1(low)":   true,
		"gemini-3.8-flash-high":    false,
		"gemini-decision":          false,
		"openai/gemini-decision-2": true,
		"":                         false,
	}
	for model, want := range cases {
		if got := isGeminiDecisionModel(model); got != want {
			t.Errorf("isGeminiDecisionModel(%q) = %v, want %v", model, got, want)
		}
	}
}
