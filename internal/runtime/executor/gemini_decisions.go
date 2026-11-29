package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxyusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	// geminiDecisionsPath is the Decisions API route. It is deliberately not
	// generateContent: a decision model answers a batch of typed questions over
	// one shared input and never generates text.
	geminiDecisionsPath = "/decisions"

	geminiDecisionsMaxQuestions = 1000
	geminiDecisionsMaxOptions   = 255
	geminiDecisionsMinOptions   = 2
	geminiDecisionsObject       = "decision"
)

// geminiDecisionKeyPattern is the Decisions API question-key grammar.
var geminiDecisionKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// isGeminiDecisionModel reports whether the request targets a Decisions API model.
func isGeminiDecisionModel(model string) bool {
	return util.IsGeminiDecisionModel(model)
}

type geminiDecisionQuestion struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria,omitempty"`
}

// decisionInputBlock matches Google's DecisionInputContent union
// (TextContent | ImageContent | AudioContent | VideoContent | DocumentContent).
type decisionInputBlock struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	Data       string          `json:"data,omitempty"`
	URI        string          `json:"uri,omitempty"`
	MimeType   string          `json:"mime_type,omitempty"`
	Resolution string          `json:"resolution,omitempty"`
	Name       string          `json:"name,omitempty"`
	Channels   *int            `json:"channels,omitempty"`
	SampleRate *int            `json:"sample_rate,omitempty"`
	Processing json.RawMessage `json:"processing,omitempty"`
}

type geminiDecisionRequest struct {
	Model     string                            `json:"model"`
	Input     json.RawMessage                   `json:"input"`
	Questions map[string]geminiDecisionQuestion `json:"questions"`
}

type geminiDecisionUsage struct {
	TotalTokens           int64 `json:"total_tokens"`
	TotalInputTokens      int64 `json:"total_input_tokens"`
	TotalOutputTokens     int64 `json:"total_output_tokens"`
	InputTokensByModality []struct {
		Modality string `json:"modality"`
		Tokens   int64  `json:"tokens"`
	} `json:"input_tokens_by_modality"`
}

// decisionAnswer carries the fields the router rewrites when a choice question
// was expanded from a plain option list.
type decisionAnswer struct {
	Type          string            `json:"type,omitempty"`
	Noul          *float64          `json:"noul,omitempty"`
	Choice        string            `json:"choice,omitempty"`
	Probabilities map[string]any    `json:"probabilities,omitempty"`
	Score         *float64          `json:"score,omitempty"`
	Legend        map[string]string `json:"legend,omitempty"`
	Confidence    *float64          `json:"confidence,omitempty"`
}

// executeGeminiDecisions performs a non-streaming Decisions API call and returns
// the answers payload for the caller. Streaming is rejected: the upstream route
// returns a single JSON answer body and has no SSE variant.
func (e *GeminiExecutor) executeGeminiDecisions(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	var err error
	defer reporter.TrackFailure(ctx, &err)

	built, legends, errBuild := buildGeminiDecisionRequest(baseModel, req.Payload)
	if errBuild != nil {
		err = statusErr{code: http.StatusBadRequest, msg: errBuild.Error()}
		return cliproxyexecutor.Response{}, err
	}
	body, errMarshal := json.Marshal(built)
	if errMarshal != nil {
		err = statusErr{code: http.StatusBadRequest, msg: "gemini decisions: invalid request payload"}
		return cliproxyexecutor.Response{}, err
	}

	url := fmt.Sprintf("%s/%s%s", resolveGeminiBaseURL(auth), glAPIVersion, geminiDecisionsPath)
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		err = errReq
		return cliproxyexecutor.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey := geminiAPIKey(auth); apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	applyGeminiHeaders(httpReq, auth, opts.Headers)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpResp, errDo := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0).Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		err = errDo
		return cliproxyexecutor.Response{}, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			helps.LogWithRequestID(ctx).Debugf("gemini decisions: close response body: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	data, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		err = errRead
		return cliproxyexecutor.Response{}, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("gemini decisions error status: %d, message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		err = newGeminiStatusErr(httpResp.StatusCode, httpResp.Header, data)
		return cliproxyexecutor.Response{}, err
	}

	out, usage, errNormalize := normalizeGeminiDecisionsResponse(baseModel, data, legends)
	if errNormalize != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errNormalize)
		err = statusErr{code: http.StatusBadGateway, msg: errNormalize.Error()}
		return cliproxyexecutor.Response{}, err
	}
	reporter.Publish(ctx, usage)
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// buildGeminiDecisionRequest converts a router request into the upstream
// Decisions API body. It accepts native Decisions API `input` blocks,
// `/v1/systemone` `state` + `questions`, Gemini `contents`/`parts`, OpenAI
// `messages` (including `image_url`, `input_audio`, `file`), and top-level
// media fields (`image`, `images`, `audio`, `video`, `document`, `file`, `pdf`).
func buildGeminiDecisionRequest(model string, payload []byte) (*geminiDecisionRequest, map[string]map[string]string, error) {
	var envelope struct {
		State      json.RawMessage            `json:"state"`
		Input      json.RawMessage            `json:"input"`
		Contents   json.RawMessage            `json:"contents"`
		Parts      json.RawMessage            `json:"parts"`
		Messages   json.RawMessage            `json:"messages"`
		Image      json.RawMessage            `json:"image"`
		Images     json.RawMessage            `json:"images"`
		InputImage json.RawMessage            `json:"input_image"`
		Audio      json.RawMessage            `json:"audio"`
		Audios     json.RawMessage            `json:"audios"`
		InputAudio json.RawMessage            `json:"input_audio"`
		Video      json.RawMessage            `json:"video"`
		Videos     json.RawMessage            `json:"videos"`
		Document   json.RawMessage            `json:"document"`
		Documents  json.RawMessage            `json:"documents"`
		File       json.RawMessage            `json:"file"`
		Files      json.RawMessage            `json:"files"`
		PDF        json.RawMessage            `json:"pdf"`
		PDFs       json.RawMessage            `json:"pdfs"`
		Questions  map[string]json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, nil, fmt.Errorf("gemini decisions: invalid JSON body: %w", err)
	}
	if len(envelope.Questions) == 0 {
		return nil, nil, fmt.Errorf("%s answers a batch of questions and cannot generate text; send {\"input\": ..., \"questions\": {...}} to POST /v1beta/decisions or POST /v1/systemone", model)
	}
	if len(envelope.Questions) > geminiDecisionsMaxQuestions {
		return nil, nil, fmt.Errorf("gemini decisions: %d questions exceeds the %d question limit", len(envelope.Questions), geminiDecisionsMaxQuestions)
	}

	var blocks []decisionInputBlock
	hasPrimarySource := false

	for _, candidate := range []json.RawMessage{envelope.Input, envelope.State, envelope.Contents, envelope.Parts} {
		if !hasJSONValue(candidate) {
			continue
		}
		hasPrimarySource = true
		parsed, errParse := parseDecisionInputValue(candidate)
		if errParse != nil {
			return nil, nil, errParse
		}
		blocks = append(blocks, parsed...)
	}

	if !hasPrimarySource && hasJSONValue(envelope.Messages) {
		parsed, errParse := parseDecisionMessages(envelope.Messages)
		if errParse != nil {
			return nil, nil, errParse
		}
		blocks = append(blocks, parsed...)
	}

	mediaFields := []struct {
		raw  json.RawMessage
		kind string
	}{
		{envelope.Images, "image"},
		{envelope.Image, "image"},
		{envelope.InputImage, "image"},
		{envelope.Audios, "audio"},
		{envelope.Audio, "audio"},
		{envelope.InputAudio, "audio"},
		{envelope.Videos, "video"},
		{envelope.Video, "video"},
		{envelope.Documents, "document"},
		{envelope.Document, "document"},
		{envelope.Files, "document"},
		{envelope.File, "document"},
		{envelope.PDFs, "document"},
		{envelope.PDF, "document"},
	}
	for _, mf := range mediaFields {
		if !hasJSONValue(mf.raw) {
			continue
		}
		parsed, errMedia := parseTopLevelMediaField(mf.raw, mf.kind)
		if errMedia != nil {
			return nil, nil, errMedia
		}
		blocks = append(blocks, parsed...)
	}

	if len(blocks) == 0 {
		return nil, nil, fmt.Errorf("gemini decisions: request has no input; set \"input\" or \"state\" (text, image, audio, video, or document)")
	}

	encodedInput, errInput := encodeDecisionInput(blocks)
	if errInput != nil {
		return nil, nil, errInput
	}

	request := &geminiDecisionRequest{
		Model:     model,
		Input:     encodedInput,
		Questions: make(map[string]geminiDecisionQuestion, len(envelope.Questions)),
	}
	legends := make(map[string]map[string]string)
	for key, rawQuestion := range envelope.Questions {
		if !geminiDecisionKeyPattern.MatchString(key) {
			return nil, nil, fmt.Errorf("gemini decisions: question key %q must match [A-Za-z0-9_-]{1,64}", key)
		}
		question, legend, errQuestion := buildGeminiDecisionQuestion(key, rawQuestion)
		if errQuestion != nil {
			return nil, nil, errQuestion
		}
		request.Questions[key] = question
		if len(legend) > 0 {
			legends[key] = legend
		}
	}
	return request, legends, nil
}

func encodeDecisionInput(blocks []decisionInputBlock) (json.RawMessage, error) {
	if len(blocks) == 1 && blocks[0].Type == "text" {
		encoded, err := json.Marshal(blocks[0].Text)
		if err != nil {
			return nil, fmt.Errorf("gemini decisions: could not encode text input: %w", err)
		}
		return encoded, nil
	}
	encoded, err := json.Marshal(blocks)
	if err != nil {
		return nil, fmt.Errorf("gemini decisions: could not encode multimodal input: %w", err)
	}
	return encoded, nil
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func parseDecisionInputValue(raw json.RawMessage) ([]decisionInputBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}

	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, fmt.Errorf("gemini decisions: invalid string input: %w", err)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, nil
		}
		return []decisionInputBlock{{Type: "text", Text: s}}, nil

	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("gemini decisions: invalid array input: %w", err)
		}
		var out []decisionInputBlock
		for _, item := range items {
			parsed, errItem := parseDecisionArrayElement(item)
			if errItem != nil {
				return nil, errItem
			}
			out = append(out, parsed...)
		}
		return out, nil

	case '{':
		return parseDecisionObjectInput(trimmed)

	default:
		return []decisionInputBlock{{Type: "text", Text: string(trimmed)}}, nil
	}
}

func parseDecisionArrayElement(raw json.RawMessage) ([]decisionInputBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, fmt.Errorf("gemini decisions: invalid string element: %w", err)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, nil
		}
		return []decisionInputBlock{{Type: "text", Text: s}}, nil
	}
	if trimmed[0] == '{' {
		return parseDecisionObjectInput(trimmed)
	}
	return []decisionInputBlock{{Type: "text", Text: string(trimmed)}}, nil
}

func parseDecisionObjectInput(raw json.RawMessage) ([]decisionInputBlock, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("gemini decisions: invalid object input: %w", err)
	}

	// Gemini Content object: {"role": "user", "parts": [...]}
	if partsRaw, ok := obj["parts"]; ok && hasJSONValue(partsRaw) {
		return parseDecisionInputValue(partsRaw)
	}

	// Message-like object: {"role": "user", "content": ...}
	if contentRaw, ok := obj["content"]; ok && hasJSONValue(contentRaw) {
		return parseDecisionInputValue(contentRaw)
	}

	// Explicit content block or Gemini Part
	if isContentBlockObject(obj) {
		block, errBlock := parseDecisionContentBlock(raw)
		if errBlock != nil {
			return nil, errBlock
		}
		if block == nil {
			return nil, nil
		}
		return []decisionInputBlock{*block}, nil
	}

	// Composite state object with text + media fields (e.g. {"text": "...", "images": [...]})
	hasCompositeMedia := false
	for _, k := range []string{"image", "images", "input_image", "audio", "audios", "input_audio", "video", "videos", "document", "documents", "file", "files", "pdf", "pdfs"} {
		if v, ok := obj[k]; ok && hasJSONValue(v) {
			hasCompositeMedia = true
			break
		}
	}
	if hasCompositeMedia {
		var out []decisionInputBlock
		if textRaw, ok := obj["text"]; ok && hasJSONValue(textRaw) {
			parsed, errText := parseDecisionInputValue(textRaw)
			if errText != nil {
				return nil, errText
			}
			out = append(out, parsed...)
		}
		for _, mf := range []struct {
			key  string
			kind string
		}{
			{"image", "image"}, {"images", "image"}, {"input_image", "image"},
			{"audio", "audio"}, {"audios", "audio"}, {"input_audio", "audio"},
			{"video", "video"}, {"videos", "video"},
			{"document", "document"}, {"documents", "document"},
			{"file", "document"}, {"files", "document"},
			{"pdf", "document"}, {"pdfs", "document"},
		} {
			if v, ok := obj[mf.key]; ok && hasJSONValue(v) {
				parsed, errMedia := parseTopLevelMediaField(v, mf.kind)
				if errMedia != nil {
					return nil, errMedia
				}
				out = append(out, parsed...)
			}
		}
		return out, nil
	}

	// Arbitrary structured JSON object (e.g. {"order": {...}, "tier": "Gold"})
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, raw); err == nil {
		return []decisionInputBlock{{Type: "text", Text: compacted.String()}}, nil
	}
	return []decisionInputBlock{{Type: "text", Text: string(raw)}}, nil
}

func isContentBlockObject(obj map[string]json.RawMessage) bool {
	for _, key := range []string{
		"type", "inlineData", "inline_data", "fileData", "file_data",
		"image_url", "input_audio", "source", "data", "uri", "url",
	} {
		if _, ok := obj[key]; ok {
			return true
		}
	}
	if _, hasText := obj["text"]; hasText && len(obj) == 1 {
		return true
	}
	return false
}

type rawDecisionBlock struct {
	Type       string          `json:"type"`
	Text       string          `json:"text"`
	Data       string          `json:"data"`
	Base64     string          `json:"base64"`
	B64JSON    string          `json:"b64_json"`
	URI        string          `json:"uri"`
	URL        string          `json:"url"`
	MimeType   string          `json:"mime_type"`
	MimeCamel  string          `json:"mimeType"`
	Format     string          `json:"format"`
	Resolution string          `json:"resolution"`
	Detail     string          `json:"detail"`
	Name       string          `json:"name"`
	Channels   *int            `json:"channels"`
	SampleRate *int            `json:"sample_rate"`
	Processing json.RawMessage `json:"processing"`
	ImageURL   json.RawMessage `json:"image_url"`
	InputAudio *struct {
		Data   string `json:"data"`
		Format string `json:"format"`
	} `json:"input_audio"`
	File *struct {
		FileData string `json:"file_data"`
		Data     string `json:"data"`
		URI      string `json:"uri"`
		URL      string `json:"url"`
		MimeType string `json:"mime_type"`
		MimeCam  string `json:"mimeType"`
		FileID   string `json:"file_id"`
	} `json:"file"`
	InlineData *struct {
		MimeType  string `json:"mime_type"`
		MimeCamel string `json:"mimeType"`
		Data      string `json:"data"`
	} `json:"inlineData"`
	InlineDataSnake *struct {
		MimeType  string `json:"mime_type"`
		MimeCamel string `json:"mimeType"`
		Data      string `json:"data"`
	} `json:"inline_data"`
	FileData *struct {
		MimeType  string `json:"mime_type"`
		MimeCamel string `json:"mimeType"`
		FileURI   string `json:"fileUri"`
		FileURISn string `json:"file_uri"`
		URI       string `json:"uri"`
	} `json:"fileData"`
	FileDataSnake *struct {
		MimeType  string `json:"mime_type"`
		MimeCamel string `json:"mimeType"`
		FileURI   string `json:"fileUri"`
		FileURISn string `json:"file_uri"`
		URI       string `json:"uri"`
	} `json:"file_data"`
	Source *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

func parseDecisionContentBlock(raw json.RawMessage) (*decisionInputBlock, error) {
	var b rawDecisionBlock
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("gemini decisions: invalid content block: %w", err)
	}

	// 1. Gemini inlineData / inline_data
	inline := b.InlineData
	if inline == nil {
		inline = b.InlineDataSnake
	}
	if inline != nil {
		mime := firstTrimmedNonEmpty(inline.MimeType, inline.MimeCamel)
		data := strings.TrimSpace(inline.Data)
		if data == "" {
			return nil, fmt.Errorf("gemini decisions: inlineData block has empty data")
		}
		if parsedMime, parsedData, ok := parseDataURI(data); ok {
			if mime == "" {
				mime = parsedMime
			}
			data = parsedData
		} else {
			data = cleanBase64(data)
		}
		kind := kindFromMimeType(mime, "image")
		if mime == "" {
			mime = sniffBase64MimeType(data, kind)
			kind = kindFromMimeType(mime, kind)
		}
		return &decisionInputBlock{
			Type:       kind,
			Data:       data,
			MimeType:   mime,
			Resolution: normalizeDecisionResolution(b.Resolution, b.Detail),
		}, nil
	}

	// 2. Gemini fileData / file_data
	fileData := b.FileData
	if fileData == nil {
		fileData = b.FileDataSnake
	}
	if fileData != nil {
		mime := firstTrimmedNonEmpty(fileData.MimeType, fileData.MimeCamel)
		uri := firstTrimmedNonEmpty(fileData.FileURI, fileData.FileURISn, fileData.URI)
		if uri == "" {
			return nil, fmt.Errorf("gemini decisions: fileData block has empty fileUri")
		}
		kind := kindFromMimeType(mime, "document")
		return &decisionInputBlock{
			Type:       kind,
			URI:        uri,
			MimeType:   mime,
			Resolution: normalizeDecisionResolution(b.Resolution, b.Detail),
		}, nil
	}

	blockType := strings.ToLower(strings.TrimSpace(b.Type))
	switch blockType {
	case "text", "input_text":
		text := strings.TrimSpace(b.Text)
		if text == "" {
			return nil, nil
		}
		return &decisionInputBlock{Type: "text", Text: text}, nil

	case "image_url", "input_image":
		return parseImageURLBlock(b)

	case "input_audio":
		if b.InputAudio != nil {
			data := strings.TrimSpace(b.InputAudio.Data)
			if data == "" {
				return nil, fmt.Errorf("gemini decisions: input_audio block has empty data")
			}
			mime := ""
			if parsedMime, parsedData, ok := parseDataURI(data); ok {
				mime = parsedMime
				data = parsedData
			} else {
				data = cleanBase64(data)
			}
			if mime == "" && strings.TrimSpace(b.InputAudio.Format) != "" {
				mime = audioMimeFromFormat(b.InputAudio.Format)
			}
			if mime == "" {
				mime = sniffBase64MimeType(data, "audio")
			}
			return &decisionInputBlock{
				Type:       "audio",
				Data:       data,
				MimeType:   mime,
				Channels:   b.Channels,
				SampleRate: b.SampleRate,
				Processing: b.Processing,
			}, nil
		}
		return buildMediaBlockFromFields("audio", b)

	case "image":
		if hasJSONValue(b.ImageURL) {
			return parseImageURLBlock(b)
		}
		return buildMediaBlockFromFields("image", b)

	case "audio":
		return buildMediaBlockFromFields("audio", b)

	case "video":
		return buildMediaBlockFromFields("video", b)

	case "document", "pdf", "file":
		if b.File != nil {
			rawRef := firstTrimmedNonEmpty(b.File.FileData, b.File.Data, b.File.URI, b.File.URL)
			mime := firstTrimmedNonEmpty(b.File.MimeType, b.File.MimeCam, b.MimeType, b.MimeCamel)
			if rawRef == "" {
				if b.File.FileID != "" {
					return nil, fmt.Errorf("gemini decisions: OpenAI file_id %q is not supported; pass base64 file_data or a public uri", b.File.FileID)
				}
				return nil, fmt.Errorf("gemini decisions: file block has no file_data or uri")
			}
			return mediaBlockFromRef("document", rawRef, mime, normalizeDecisionResolution(b.Resolution, b.Detail), b)
		}
		return buildMediaBlockFromFields("document", b)

	case "":
		if strings.TrimSpace(b.Text) != "" {
			return &decisionInputBlock{Type: "text", Text: strings.TrimSpace(b.Text)}, nil
		}
		if hasJSONValue(b.ImageURL) {
			return parseImageURLBlock(b)
		}
		if b.InputAudio != nil {
			b.Type = "input_audio"
			return parseDecisionContentBlock(raw)
		}
		if firstTrimmedNonEmpty(b.Data, b.Base64, b.B64JSON, b.URI, b.URL) != "" || b.Source != nil {
			mime := firstTrimmedNonEmpty(b.MimeType, b.MimeCamel)
			kind := kindFromMimeType(mime, "image")
			return buildMediaBlockFromFields(kind, b)
		}
		return nil, fmt.Errorf("gemini decisions: unrecognized content block without type or data")

	default:
		return nil, fmt.Errorf("gemini decisions: unsupported input block type %q (expected text, image, audio, video, or document)", b.Type)
	}
}

func parseImageURLBlock(b rawDecisionBlock) (*decisionInputBlock, error) {
	var urlStr string
	detail := b.Detail
	if hasJSONValue(b.ImageURL) {
		trimmed := bytes.TrimSpace(b.ImageURL)
		if trimmed[0] == '"' {
			_ = json.Unmarshal(trimmed, &urlStr)
		} else if trimmed[0] == '{' {
			var obj struct {
				URL    string `json:"url"`
				URI    string `json:"uri"`
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return nil, fmt.Errorf("gemini decisions: invalid image_url object: %w", err)
			}
			urlStr = firstTrimmedNonEmpty(obj.URL, obj.URI)
			if detail == "" {
				detail = obj.Detail
			}
		}
	}
	if urlStr == "" {
		urlStr = firstTrimmedNonEmpty(b.URI, b.URL, b.Data, b.Base64, b.B64JSON)
	}
	if urlStr == "" {
		return nil, fmt.Errorf("gemini decisions: image block has no url, uri, or data")
	}
	mime := firstTrimmedNonEmpty(b.MimeType, b.MimeCamel)
	return mediaBlockFromRef("image", urlStr, mime, normalizeDecisionResolution(b.Resolution, detail), b)
}

func buildMediaBlockFromFields(kind string, b rawDecisionBlock) (*decisionInputBlock, error) {
	mime := firstTrimmedNonEmpty(b.MimeType, b.MimeCamel)
	if mime == "" && b.Format != "" && kind == "audio" {
		mime = audioMimeFromFormat(b.Format)
	}
	res := normalizeDecisionResolution(b.Resolution, b.Detail)

	if b.Source != nil {
		if mime == "" {
			mime = strings.TrimSpace(b.Source.MediaType)
		}
		ref := firstTrimmedNonEmpty(b.Source.Data, b.Source.URL)
		if ref == "" {
			return nil, fmt.Errorf("gemini decisions: %s source block has no data or url", kind)
		}
		return mediaBlockFromRef(kind, ref, mime, res, b)
	}

	if data := firstTrimmedNonEmpty(b.Data, b.Base64, b.B64JSON); data != "" {
		return mediaBlockFromRef(kind, data, mime, res, b)
	}
	if uri := firstTrimmedNonEmpty(b.URI, b.URL); uri != "" {
		return mediaBlockFromRef(kind, uri, mime, res, b)
	}
	return nil, fmt.Errorf("gemini decisions: %s block requires data or uri", kind)
}

func mediaBlockFromRef(defaultKind, ref, mime, resolution string, b rawDecisionBlock) (*decisionInputBlock, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("gemini decisions: %s block has empty media reference", defaultKind)
	}

	block := &decisionInputBlock{
		Type:       defaultKind,
		Resolution: resolution,
		Name:       strings.TrimSpace(b.Name),
		Channels:   b.Channels,
		SampleRate: b.SampleRate,
		Processing: b.Processing,
	}

	if parsedMime, parsedData, ok := parseDataURI(ref); ok {
		if mime == "" {
			mime = parsedMime
		}
		block.Data = parsedData
		block.MimeType = mime
		if mime != "" {
			block.Type = kindFromMimeType(mime, defaultKind)
		}
		return block, nil
	}

	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		block.URI = ref
		block.MimeType = mime
		if mime != "" {
			block.Type = kindFromMimeType(mime, defaultKind)
		}
		return block, nil
	}

	if strings.HasPrefix(lower, "data:") {
		return nil, fmt.Errorf("gemini decisions: %s data URI must be base64-encoded (data:<mime>;base64,...)", defaultKind)
	}

	cleaned := cleanBase64(ref)
	if cleaned == "" {
		return nil, fmt.Errorf("gemini decisions: %s block has empty base64 data", defaultKind)
	}
	if mime == "" {
		mime = sniffBase64MimeType(cleaned, defaultKind)
	}
	block.Data = cleaned
	block.MimeType = mime
	block.Type = kindFromMimeType(mime, defaultKind)
	return block, nil
}

func parseTopLevelMediaField(raw json.RawMessage, defaultKind string) ([]decisionInputBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("gemini decisions: invalid %s array: %w", defaultKind, err)
		}
		var out []decisionInputBlock
		for _, item := range items {
			parsed, errItem := parseSingleTopLevelMediaItem(item, defaultKind)
			if errItem != nil {
				return nil, errItem
			}
			if parsed != nil {
				out = append(out, *parsed)
			}
		}
		return out, nil
	}
	parsed, errItem := parseSingleTopLevelMediaItem(trimmed, defaultKind)
	if errItem != nil {
		return nil, errItem
	}
	if parsed == nil {
		return nil, nil
	}
	return []decisionInputBlock{*parsed}, nil
}

func parseSingleTopLevelMediaItem(raw json.RawMessage, defaultKind string) (*decisionInputBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, fmt.Errorf("gemini decisions: invalid %s string: %w", defaultKind, err)
		}
		if strings.TrimSpace(s) == "" {
			return nil, nil
		}
		return mediaBlockFromRef(defaultKind, s, "", "", rawDecisionBlock{})
	}
	if trimmed[0] == '{' {
		var b rawDecisionBlock
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return nil, fmt.Errorf("gemini decisions: invalid %s object: %w", defaultKind, err)
		}
		if b.Type != "" || b.InlineData != nil || b.InlineDataSnake != nil || b.FileData != nil || b.FileDataSnake != nil || hasJSONValue(b.ImageURL) || b.InputAudio != nil {
			return parseDecisionContentBlock(trimmed)
		}
		return buildMediaBlockFromFields(defaultKind, b)
	}
	return nil, fmt.Errorf("gemini decisions: %s entry must be a string or object", defaultKind)
}

func parseDecisionMessages(raw json.RawMessage) ([]decisionInputBlock, error) {
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, fmt.Errorf("gemini decisions: invalid messages array: %w", err)
	}
	var out []decisionInputBlock
	multiMessage := len(messages) > 1
	for _, msg := range messages {
		blocks, errMsg := parseDecisionInputValue(msg.Content)
		if errMsg != nil {
			return nil, errMsg
		}
		role := strings.TrimSpace(msg.Role)
		for _, blk := range blocks {
			if blk.Type == "text" && multiMessage && role != "" {
				blk.Text = role + ": " + blk.Text
			}
			out = append(out, blk)
		}
	}
	return out, nil
}

func parseDataURI(raw string) (mimeType string, b64 string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "data:") {
		return "", "", false
	}
	comma := strings.IndexByte(trimmed, ',')
	if comma < 0 {
		return "", "", false
	}
	meta := trimmed[5:comma]
	payload := trimmed[comma+1:]
	parts := strings.Split(meta, ";")
	hasBase64 := false
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if i == 0 && strings.Contains(p, "/") {
			mimeType = strings.ToLower(p)
		} else if strings.EqualFold(p, "base64") {
			hasBase64 = true
		}
	}
	if !hasBase64 {
		return "", "", false
	}
	return mimeType, cleanBase64(payload), true
}

func cleanBase64(s string) string {
	s = strings.TrimSpace(s)
	if !strings.ContainsAny(s, " \t\r\n") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func sniffBase64MimeType(b64 string, fallbackKind string) string {
	prefixLen := len(b64)
	if prefixLen > 32 {
		prefixLen = 32
	}
	prefix := strings.TrimRight(b64[:prefixLen], "=")
	if len(prefix) >= 4 {
		if decoded, err := base64.RawStdEncoding.DecodeString(prefix); err == nil && len(decoded) >= 4 {
			switch {
			case len(decoded) >= 3 && decoded[0] == 0xFF && decoded[1] == 0xD8 && decoded[2] == 0xFF:
				return "image/jpeg"
			case len(decoded) >= 8 && string(decoded[:8]) == "\x89PNG\r\n\x1a\n":
				return "image/png"
			case len(decoded) >= 6 && (string(decoded[:6]) == "GIF87a" || string(decoded[:6]) == "GIF89a"):
				return "image/gif"
			case len(decoded) >= 12 && string(decoded[:4]) == "RIFF" && string(decoded[8:12]) == "WEBP":
				return "image/webp"
			case len(decoded) >= 5 && string(decoded[:5]) == "%PDF-":
				return "application/pdf"
			case len(decoded) >= 12 && string(decoded[:4]) == "RIFF" && string(decoded[8:12]) == "WAVE":
				return "audio/wav"
			case len(decoded) >= 4 && string(decoded[:4]) == "OggS":
				return "audio/ogg"
			case len(decoded) >= 4 && string(decoded[:4]) == "fLaC":
				return "audio/flac"
			case len(decoded) >= 3 && string(decoded[:3]) == "ID3":
				return "audio/mpeg"
			case decoded[0] == 0xFF && (decoded[1]&0xE0) == 0xE0:
				return "audio/mpeg"
			case len(decoded) >= 4 && decoded[0] == 0x1A && decoded[1] == 0x45 && decoded[2] == 0xDF && decoded[3] == 0xA3:
				return "video/webm"
			case len(decoded) >= 8 && string(decoded[4:8]) == "ftyp":
				return "video/mp4"
			}
		}
	}
	switch fallbackKind {
	case "image":
		return "image/png"
	case "audio":
		return "audio/mpeg"
	case "video":
		return "video/mp4"
	case "document":
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}

func kindFromMimeType(mime string, fallback string) string {
	m := strings.ToLower(strings.TrimSpace(mime))
	if idx := strings.IndexByte(m, ';'); idx >= 0 {
		m = strings.TrimSpace(m[:idx])
	}
	switch {
	case strings.HasPrefix(m, "image/"):
		return "image"
	case strings.HasPrefix(m, "audio/"):
		return "audio"
	case strings.HasPrefix(m, "video/"):
		return "video"
	case m == "application/pdf" || strings.HasPrefix(m, "application/") || strings.HasPrefix(m, "text/"):
		return "document"
	case fallback != "":
		return fallback
	default:
		return "document"
	}
}

func audioMimeFromFormat(format string) string {
	f := strings.ToLower(strings.TrimSpace(format))
	switch f {
	case "":
		return ""
	case "mp3":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "m4a", "mp4":
		return "audio/mp4"
	case "webm":
		return "audio/webm"
	default:
		if strings.Contains(f, "/") {
			return f
		}
		return "audio/" + f
	}
}

func normalizeDecisionResolution(resolution, detail string) string {
	r := strings.ToLower(strings.TrimSpace(resolution))
	switch r {
	case "low", "medium", "high", "ultra_high":
		return r
	}
	d := strings.ToLower(strings.TrimSpace(detail))
	switch d {
	case "low", "medium", "high", "ultra_high":
		return d
	default:
		return ""
	}
}

func firstTrimmedNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func buildGeminiDecisionQuestion(key string, raw json.RawMessage) (geminiDecisionQuestion, map[string]string, error) {
	var parsed struct {
		Type         string          `json:"type"`
		Instructions string          `json:"instructions"`
		Prompt       string          `json:"prompt"`
		Criterion    string          `json:"criterion"`
		Criteria     json.RawMessage `json:"criteria"`
		Options      []string        `json:"options"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: question %q must be an object", key)
	}

	instructions := strings.TrimSpace(parsed.Instructions)
	if instructions == "" {
		instructions = strings.TrimSpace(parsed.Prompt)
	}
	if instructions == "" {
		instructions = strings.TrimSpace(parsed.Criterion)
	}
	if instructions == "" {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: question %q has no instructions", key)
	}

	questionType := strings.ToLower(strings.TrimSpace(parsed.Type))
	switch questionType {
	case "", "noul", "boolean":
		criteria, errCriteria := noulCriteria(key, parsed.Criteria)
		if errCriteria != nil {
			return geminiDecisionQuestion{}, nil, errCriteria
		}
		return geminiDecisionQuestion{Type: "noul", Instructions: instructions, Criteria: criteria}, nil, nil
	case "choice":
		if len(parsed.Criteria) > 0 {
			if _, err := decodeCriteriaObject(key, parsed.Criteria); err != nil {
				return geminiDecisionQuestion{}, nil, err
			}
			return geminiDecisionQuestion{Type: "choice", Instructions: instructions, Criteria: parsed.Criteria}, nil, nil
		}
		return expandChoiceOptions(key, instructions, parsed.Options)
	case "score":
		if len(parsed.Criteria) > 0 {
			if _, err := decodeCriteriaLevels(key, parsed.Criteria); err != nil {
				return geminiDecisionQuestion{}, nil, err
			}
			return geminiDecisionQuestion{Type: "score", Instructions: instructions, Criteria: parsed.Criteria}, nil, nil
		}
		return expandScoreOptions(key, instructions, parsed.Options)
	default:
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: question %q has unsupported type %q (expected noul, choice, or score)", key, parsed.Type)
	}
}

// expandChoiceOptions converts the router's plain option list into Decisions API
// choice criteria. Option keys must satisfy the key grammar, so labels travel as
// descriptions under generated keys and are restored in the response.
func expandChoiceOptions(key, instructions string, options []string) (geminiDecisionQuestion, map[string]string, error) {
	labels := trimNonEmpty(options)
	if len(labels) < geminiDecisionsMinOptions {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: choice question %q needs at least %d options", key, geminiDecisionsMinOptions)
	}
	if len(labels) > geminiDecisionsMaxOptions {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: choice question %q has %d options, limit is %d", key, len(labels), geminiDecisionsMaxOptions)
	}
	criteria := make(map[string]string, len(labels))
	legend := make(map[string]string, len(labels))
	for i, label := range labels {
		optionKey := fmt.Sprintf("option_%d", i+1)
		criteria[optionKey] = label
		legend[optionKey] = label
	}
	encoded, err := json.Marshal(criteria)
	if err != nil {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: choice question %q criteria could not be encoded", key)
	}
	return geminiDecisionQuestion{Type: "choice", Instructions: instructions, Criteria: encoded}, legend, nil
}

// expandScoreOptions maps an ordered option list onto Decisions API score levels.
func expandScoreOptions(key, instructions string, options []string) (geminiDecisionQuestion, map[string]string, error) {
	levels := trimNonEmpty(options)
	if len(levels) < geminiDecisionsMinOptions {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: score question %q needs at least %d levels", key, geminiDecisionsMinOptions)
	}
	if len(levels) > geminiDecisionsMaxOptions {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: score question %q has %d levels, limit is %d", key, len(levels), geminiDecisionsMaxOptions)
	}
	encoded, err := json.Marshal(levels)
	if err != nil {
		return geminiDecisionQuestion{}, nil, fmt.Errorf("gemini decisions: score question %q levels could not be encoded", key)
	}
	return geminiDecisionQuestion{Type: "score", Instructions: instructions, Criteria: encoded}, nil, nil
}

// noulCriteria validates and returns optional yes/no criteria. Google's shape is
// an object of string descriptions (true_description / false_description).
func noulCriteria(key string, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var criteria map[string]string
	if err := json.Unmarshal(raw, &criteria); err != nil || len(criteria) == 0 {
		return nil, fmt.Errorf("gemini decisions: question %q criteria must be an object of string descriptions", key)
	}
	return raw, nil
}

func decodeCriteriaObject(key string, raw json.RawMessage) (map[string]string, error) {
	var criteria map[string]string
	if err := json.Unmarshal(raw, &criteria); err != nil || len(criteria) == 0 {
		return nil, fmt.Errorf("gemini decisions: question %q criteria must be an object of option → description", key)
	}
	return criteria, nil
}

func decodeCriteriaLevels(key string, raw json.RawMessage) ([]string, error) {
	var levels []string
	if err := json.Unmarshal(raw, &levels); err != nil || len(levels) < geminiDecisionsMinOptions {
		return nil, fmt.Errorf("gemini decisions: question %q criteria must be an ordered array of at least %d levels", key, geminiDecisionsMinOptions)
	}
	return levels, nil
}

// normalizeGeminiDecisionsResponse restores expanded choice labels and returns
// the router-facing answer payload plus token accounting.
func normalizeGeminiDecisionsResponse(model string, body []byte, legends map[string]map[string]string) ([]byte, cliproxyusage.Detail, error) {
	var envelope struct {
		Answers        map[string]decisionAnswer `json:"answers"`
		PromptFeedback json.RawMessage           `json:"prompt_feedback"`
		Usage          geminiDecisionUsage       `json:"usage"`
		Error          *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, cliproxyusage.Detail{}, fmt.Errorf("gemini decisions: upstream returned an unreadable body")
	}
	if envelope.Error != nil {
		message := strings.TrimSpace(envelope.Error.Message)
		if message == "" {
			message = strings.TrimSpace(envelope.Error.Status)
		}
		if message == "" {
			message = "upstream decision request failed"
		}
		return nil, cliproxyusage.Detail{}, fmt.Errorf("gemini decisions: %s", message)
	}
	if envelope.Answers == nil {
		return nil, cliproxyusage.Detail{}, fmt.Errorf("gemini decisions: upstream response carried no answers")
	}

	for key, legend := range legends {
		answer, ok := envelope.Answers[key]
		if !ok || answer.Choice == "" {
			continue
		}
		label, okLabel := legend[answer.Choice]
		if !okLabel {
			continue
		}
		rewritten := make(map[string]any, len(answer.Probabilities))
		keys := make([]string, 0, len(answer.Probabilities))
		for optionKey := range answer.Probabilities {
			keys = append(keys, optionKey)
		}
		sort.Strings(keys)
		for _, optionKey := range keys {
			target := optionKey
			if mapped, okMap := legend[optionKey]; okMap {
				target = mapped
			}
			rewritten[target] = answer.Probabilities[optionKey]
		}
		answer.Choice = label
		answer.Probabilities = rewritten
		answer.Legend = legend
		envelope.Answers[key] = answer
	}

	respMap := map[string]any{
		"model":   model,
		"object":  geminiDecisionsObject,
		"answers": envelope.Answers,
		"usage":   envelope.Usage,
	}
	if hasJSONValue(envelope.PromptFeedback) {
		respMap["prompt_feedback"] = envelope.PromptFeedback
	}
	out, errMarshal := json.Marshal(respMap)
	if errMarshal != nil {
		return nil, cliproxyusage.Detail{}, fmt.Errorf("gemini decisions: could not encode answers")
	}
	return out, decisionsUsageDetail(envelope.Usage), nil
}

func decisionsUsageDetail(usage geminiDecisionUsage) cliproxyusage.Detail {
	detail := cliproxyusage.Detail{
		InputTokens:  usage.TotalInputTokens,
		OutputTokens: usage.TotalOutputTokens,
		TotalTokens:  usage.TotalTokens,
	}
	if detail.TotalTokens == 0 {
		detail.TotalTokens = detail.InputTokens + detail.OutputTokens
	}
	for _, modality := range usage.InputTokensByModality {
		tokens := modality.Tokens
		switch strings.ToLower(strings.TrimSpace(modality.Modality)) {
		case "text":
			detail.TextInputTokens = &tokens
		case "image":
			detail.ImageInputTokens = &tokens
		case "audio":
			detail.AudioInputTokens = &tokens
		case "video":
			detail.VideoInputTokens = &tokens
		case "document", "file", "pdf":
			detail.FileInputTokens = &tokens
		}
	}
	return detail
}

func trimNonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
