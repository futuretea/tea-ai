package ir

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ParseGeminiRequest decodes a Gemini generateContent JSON request into star IR.
func ParseGeminiRequest(body []byte, model string, stream bool) (*Request, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse gemini request: %w", err)
	}
	req := &Request{
		Model:      model,
		Stream:     stream,
		Tools:      parseGeminiTools(raw["tools"]),
		ToolChoice: parseGeminiToolChoice(raw["toolConfig"]),
	}
	if si, ok := raw["systemInstruction"].(map[string]any); ok {
		if txt := extractGeminiPartsText(si["parts"]); txt != "" {
			req.System = append(req.System, SystemPart{Text: txt})
		}
	}
	if gc, ok := raw["generationConfig"].(map[string]any); ok {
		req.MaxTokens = intFromAny(gc["maxOutputTokens"])
		req.Temperature = optFloat(gc["temperature"])
		req.TopP = optFloat(gc["topP"])
		req.Stop = parseStopField(gc["stopSequences"])
		req.Thinking = parseGeminiThinking(gc["thinkingConfig"])
	}
	if contents, ok := raw["contents"].([]any); ok {
		pendingIDs := make(map[string][]string)
		seq := 0
		for _, item := range contents {
			if cm, ok := item.(map[string]any); ok {
				req.Messages = append(req.Messages, parseGeminiContent(cm, pendingIDs, &seq)...)
			}
		}
	}
	return req, nil
}

func parseGeminiContent(cm map[string]any, pendingIDs map[string][]string, seq *int) []Message {
	role := strVal(cm["role"])
	switch role {
	case "model":
		role = "assistant"
	case "":
		role = "user"
	}
	parts, ok := cm["parts"].([]any)
	if !ok {
		return nil
	}
	var toolRes []ContentPart
	var regular []ContentPart
	for idx, rawPart := range parts {
		pm, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := parseGeminiPart(pm, idx, pendingIDs, seq); ok {
			if p.Kind == PartToolResult {
				toolRes = append(toolRes, p)
			} else {
				regular = append(regular, p)
			}
		}
	}
	var out []Message
	if len(toolRes) > 0 {
		out = append(out, Message{Role: "tool", Parts: toolRes})
	}
	if len(regular) > 0 {
		out = append(out, Message{Role: role, Parts: regular})
	}
	return out
}

func parseGeminiPart(pm map[string]any, idx int, pendingIDs map[string][]string, seq *int) (ContentPart, bool) {
	if fc, ok := pm["functionCall"].(map[string]any); ok {
		return parseGeminiFunctionCall(fc, idx, pendingIDs, seq), true
	}
	if fr, ok := pm["functionResponse"].(map[string]any); ok {
		return parseGeminiFunctionResponse(fr, pendingIDs), true
	}
	if inline, ok := pm["inlineData"].(map[string]any); ok {
		return ContentPart{Kind: PartImageBase64, MediaType: strVal(inline["mimeType"]), Data: strVal(inline["data"])}, true
	}
	isThought := boolVal(pm["thought"])
	txt := strVal(pm["text"])
	sig := strVal(pm["thoughtSignature"])
	if isThought || (txt == "" && sig != "") {
		return ContentPart{Kind: PartThinking, Text: txt, Signature: sig, Issuer: "gemini"}, true
	}
	if txt != "" {
		return ContentPart{Kind: PartText, Text: txt}, true
	}
	return ContentPart{}, false
}

func parseGeminiFunctionCall(fc map[string]any, idx int, pendingIDs map[string][]string, seq *int) ContentPart {
	args, _ := json.Marshal(fc["args"])
	name := strVal(fc["name"])
	id := DecodeToolID(strVal(fc["id"]))
	if id == "" {
		n := idx
		if seq != nil {
			n = *seq
			*seq++
		}
		id = fmt.Sprintf("gem_call_%d", n)
		if pendingIDs != nil && name != "" {
			pendingIDs[name] = append(pendingIDs[name], id)
		}
	}
	return ContentPart{Kind: PartToolUse, ToolID: id, ToolName: name, ToolArgs: defaultJSONArgs(string(args))}
}

func parseGeminiFunctionResponse(fr map[string]any, pendingIDs map[string][]string) ContentPart {
	respRaw, _ := json.Marshal(fr["response"])
	name := strVal(fr["name"])
	id := DecodeToolID(strVal(fr["id"]))
	if id == "" && pendingIDs != nil && len(pendingIDs[name]) > 0 {
		id = pendingIDs[name][0]
		pendingIDs[name] = pendingIDs[name][1:]
	}
	if id == "" {
		id = name
	}
	return ContentPart{Kind: PartToolResult, ToolID: id, ToolName: name, Text: string(respRaw)}
}

func parseGeminiTools(raw any) []ToolDef {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ToolDef
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		decls, ok := m["functionDeclarations"].([]any)
		if !ok {
			continue
		}
		for _, d := range decls {
			dm, ok := d.(map[string]any)
			if !ok {
				continue
			}
			params, _ := dm["parameters"].(map[string]any)
			out = append(out, ToolDef{
				Name:        strVal(dm["name"]),
				Description: strVal(dm["description"]),
				Parameters:  params,
			})
		}
	}
	return out
}

func parseGeminiToolChoice(raw any) *ToolChoice {
	tc, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	fcc, ok := tc["functionCallingConfig"].(map[string]any)
	if !ok {
		return nil
	}
	switch strings.ToUpper(strVal(fcc["mode"])) {
	case "AUTO":
		return &ToolChoice{Mode: "auto"}
	case "NONE":
		return &ToolChoice{Mode: "none"}
	case "ANY":
		if names, ok := fcc["allowedFunctionNames"].([]any); ok && len(names) == 1 {
			if name := strVal(names[0]); name != "" {
				return &ToolChoice{Mode: "tool", Name: name}
			}
		}
		return &ToolChoice{Mode: "required"}
	default:
		return nil
	}
}

func buildGeminiToolConfig(tc *ToolChoice) map[string]any {
	if tc == nil {
		return nil
	}
	switch tc.Mode {
	case "auto":
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}
	case "none":
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
	case "required":
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
	case "tool":
		if tc.Name != "" {
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY", "allowedFunctionNames": []any{tc.Name}}}
		}
	}
	return nil
}

func parseGeminiThinking(raw any) *ThinkingSpec {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	if _, exists := m["thinkingBudget"]; !exists {
		return nil
	}
	b := intFromAny(m["thinkingBudget"])
	if b <= 0 {
		return &ThinkingSpec{Mode: ThinkingNone}
	}
	return &ThinkingSpec{Mode: ThinkingBudget, Budget: b}
}

// BuildGeminiRequest encodes star IR into a Gemini generateContent JSON body.
func BuildGeminiRequest(req *Request) ([]byte, error) {
	aligned := AlignMessages(req.Messages, "gemini", true)
	out := map[string]any{
		"contents": buildGeminiContents(aligned),
	}
	if sys := joinSystemParts(req.System); sys != "" {
		out["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": sys}}}
	}
	if len(req.Tools) > 0 {
		decls := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  defaultJSONSchema(t.Parameters),
			})
		}
		out["tools"] = []any{map[string]any{"functionDeclarations": decls}}
	}
	if tc := buildGeminiToolConfig(req.ToolChoice); tc != nil {
		out["toolConfig"] = tc
	}
	if gc := buildGeminiGenConfig(req); len(gc) > 0 {
		out["generationConfig"] = gc
	}
	return json.Marshal(out)
}

func buildGeminiContents(msgs []Message) []any {
	out := make([]any, 0, len(msgs))
	for _, m := range msgs {
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		parts := buildGeminiParts(m.Parts)
		if len(parts) == 0 {
			continue
		}
		if n := len(out); n > 0 {
			if prev, ok := out[n-1].(map[string]any); ok && prev["role"] == role {
				prev["parts"] = append(prev["parts"].([]any), parts...)
				continue
			}
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	return out
}

func buildGeminiParts(parts []ContentPart) []any {
	var out []any
	for _, p := range parts {
		if m, ok := buildGeminiPart(p); ok {
			out = append(out, m)
		}
	}
	return out
}

func buildGeminiPart(p ContentPart) (map[string]any, bool) {
	switch p.Kind {
	case PartText:
		return buildGeminiTextPart(p)
	case PartThinking:
		return buildGeminiThinkingPart(p)
	case PartImageBase64:
		return map[string]any{"inlineData": map[string]any{"mimeType": defaultMediaType(p.MediaType), "data": p.Data}}, true
	case PartToolUse:
		return buildGeminiToolUsePart(p), true
	case PartToolResult:
		return map[string]any{"functionResponse": map[string]any{
			"id": EncodeToolID(p.ToolID, maxSafeToolID), "name": firstNonEmptyStr(p.ToolName, "tool"),
			"response": map[string]any{"output": p.Text, "is_error": p.IsError},
		}}, true
	default:
		return nil, false
	}
}

func buildGeminiTextPart(p ContentPart) (map[string]any, bool) {
	if p.Text == "" {
		return nil, false
	}
	return map[string]any{"text": p.Text}, true
}

func buildGeminiThinkingPart(p ContentPart) (map[string]any, bool) {
	if p.Text == "" && p.Signature == "" {
		return nil, false
	}
	m := map[string]any{"thought": true, "text": p.Text}
	if p.Signature != "" && (p.Issuer == "" || p.Issuer == "gemini") {
		m["thoughtSignature"] = p.Signature
	}
	return m, true
}

func buildGeminiToolUsePart(p ContentPart) map[string]any {
	args := unmarshalJSONObjectArgs(p.ToolArgs)
	return map[string]any{"functionCall": map[string]any{
		"id": EncodeToolID(p.ToolID, maxSafeToolID), "name": p.ToolName, "args": args,
	}}
}

func buildGeminiGenConfig(req *Request) map[string]any {
	gc := make(map[string]any)
	if req.MaxTokens > 0 {
		gc["maxOutputTokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		gc["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		gc["topP"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		gc["stopSequences"] = req.Stop
	}
	if budget, ok := EffectiveThinkingBudget(req.Thinking); ok {
		if budget == 0 {
			gc["thinkingConfig"] = map[string]any{"thinkingBudget": 0}
		} else {
			gc["thinkingConfig"] = map[string]any{"thinkingBudget": budget, "includeThoughts": true}
		}
	}
	return gc
}

func extractGeminiPartsText(raw any) string {
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	var out string
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out += strVal(m["text"])
		}
	}
	return out
}
