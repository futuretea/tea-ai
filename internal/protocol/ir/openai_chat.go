package ir

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ParseOpenAIChatRequest decodes an OpenAI Chat Completions JSON request into star IR.
func ParseOpenAIChatRequest(body []byte) (*Request, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse openai chat request: %w", err)
	}
	req := &Request{
		Model:       strVal(raw["model"]),
		Stream:      boolVal(raw["stream"]),
		MaxTokens:   firstPosInt(intFromAny(raw["max_completion_tokens"]), intFromAny(raw["max_tokens"])),
		Temperature: optFloat(raw["temperature"]),
		TopP:        optFloat(raw["top_p"]),
		Stop:        parseStopField(raw["stop"]),
		ToolChoice:  parseOpenAIToolChoice(raw["tool_choice"]),
		Tools:       parseOpenAIChatTools(raw["tools"]),
	}
	if rf, ok := raw["response_format"].(map[string]any); ok {
		req.ResponseFormat = rf
	}
	if eff := strVal(raw["reasoning_effort"]); eff != "" {
		req.Thinking = parseThinkingDirective(strings.ToLower(eff))
	}
	parseOpenAIChatMessages(raw["messages"], req)
	return req, nil
}

func parseOpenAIChatMessages(raw any, req *Request) {
	items, ok := raw.([]any)
	if !ok {
		return
	}
	seenNonSystem := false
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strVal(m["role"])
		if (role == "system" || role == "developer") && !seenNonSystem {
			if txt := extractPlainText(m["content"]); txt != "" {
				req.System = append(req.System, SystemPart{Text: txt})
			}
			continue
		}
		seenNonSystem = true
		req.Messages = append(req.Messages, convertOpenAIChatMessage(role, m))
	}
}

func convertOpenAIChatMessage(role string, m map[string]any) Message {
	if role == "developer" {
		role = "system"
	}
	if role == "tool" {
		return Message{
			Role: "tool",
			Parts: []ContentPart{{
				Kind:     PartToolResult,
				ToolID:   DecodeToolID(strVal(m["tool_call_id"])),
				ToolName: strVal(m["name"]),
				Text:     extractPlainText(m["content"]),
			}},
		}
	}
	var parts []ContentPart
	if rc := firstNonEmptyStr(strVal(m["reasoning_content"]), strVal(m["reasoning"])); rc != "" {
		parts = append(parts, ContentPart{Kind: PartThinking, Text: rc, Issuer: "openai"})
	}
	parts = append(parts, parseOpenAIContentParts(m["content"])...)
	if tcs, ok := m["tool_calls"].([]any); ok {
		for _, item := range tcs {
			if part, ok := parseOpenAIToolCall(item); ok {
				parts = append(parts, part)
			}
		}
	}
	return Message{Role: role, Parts: parts}
}

func parseOpenAIContentParts(raw any) []ContentPart {
	if s, ok := raw.(string); ok {
		if s == "" {
			return nil
		}
		return []ContentPart{{Kind: PartText, Text: s}}
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ContentPart
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch strVal(m["type"]) {
		case "text", "input_text", "output_text":
			if txt := strVal(m["text"]); txt != "" {
				out = append(out, ContentPart{Kind: PartText, Text: txt})
			}
		case "image_url":
			if p, ok := parseOpenAIImagePart(m["image_url"]); ok {
				out = append(out, p)
			}
		}
	}
	return out
}

func parseOpenAIImagePart(raw any) (ContentPart, bool) {
	var u string
	switch v := raw.(type) {
	case string:
		u = v
	case map[string]any:
		u = strVal(v["url"])
	}
	if u == "" {
		return ContentPart{}, false
	}
	if media, data, ok := splitDataURI(u); ok {
		return ContentPart{Kind: PartImageBase64, MediaType: media, Data: data}, true
	}
	return ContentPart{Kind: PartImageURL, URL: u}, true
}

func parseOpenAIToolCall(raw any) (ContentPart, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return ContentPart{}, false
	}
	fn, _ := m["function"].(map[string]any)
	name := strVal(fn["name"])
	if name == "" {
		return ContentPart{}, false
	}
	args := strVal(fn["arguments"])
	if args == "" {
		args = "{}"
	}
	return ContentPart{
		Kind:     PartToolUse,
		ToolID:   DecodeToolID(strVal(m["id"])),
		ToolName: name,
		ToolArgs: args,
	}, true
}

func parseOpenAIChatTools(raw any) []ToolDef {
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
		fn, ok := m["function"].(map[string]any)
		if !ok {
			continue
		}
		params, _ := fn["parameters"].(map[string]any)
		out = append(out, ToolDef{
			Name:        strVal(fn["name"]),
			Description: strVal(fn["description"]),
			Parameters:  params,
		})
	}
	return out
}

func parseOpenAIToolChoice(raw any) *ToolChoice {
	if s, ok := raw.(string); ok && s != "" {
		return &ToolChoice{Mode: s}
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	if fn, ok := m["function"].(map[string]any); ok {
		return &ToolChoice{Mode: "tool", Name: strVal(fn["name"])}
	}
	if name := strVal(m["name"]); name != "" {
		return &ToolChoice{Mode: "tool", Name: name}
	}
	return nil
}

// BuildOpenAIChatRequest encodes star IR into an OpenAI Chat Completions JSON request.
func BuildOpenAIChatRequest(req *Request) ([]byte, error) {
	aligned := AlignMessages(req.Messages, "openai", false)
	msgs := make([]any, 0, len(req.System)+len(aligned))
	for _, sys := range req.System {
		if sys.Text != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": sys.Text})
		}
	}
	for _, m := range aligned {
		msgs = append(msgs, buildOpenAIChatMessages(m)...)
	}
	out := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   req.Stream,
	}
	if req.Stream {
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	applyOpenAIChatParams(out, req)
	return json.Marshal(out)
}

func buildOpenAIChatMessages(m Message) []any {
	if m.Role == "tool" {
		return buildOpenAIChatToolResults(m.Parts)
	}
	acc := collectOpenAIChatParts(m.Parts)
	msg := map[string]any{"role": m.Role}
	switch {
	case acc.hasMedia:
		msg["content"] = acc.textParts
	case acc.plainText.Len() > 0 || len(acc.toolCalls) == 0:
		msg["content"] = acc.plainText.String()
	default:
		msg["content"] = nil
	}
	if acc.reasoning.Len() > 0 {
		msg["reasoning_content"] = acc.reasoning.String()
	}
	if len(acc.toolCalls) > 0 {
		msg["tool_calls"] = acc.toolCalls
	}
	return []any{msg}
}

func buildOpenAIChatToolResults(parts []ContentPart) []any {
	var out []any
	for _, p := range parts {
		if p.Kind == PartToolResult {
			out = append(out, map[string]any{
				"role": "tool", "tool_call_id": EncodeToolID(p.ToolID, maxOpenAIToolID), "content": p.Text,
			})
		}
	}
	return out
}

type openAIChatPartAcc struct {
	textParts []any
	plainText strings.Builder
	hasMedia  bool
	reasoning strings.Builder
	toolCalls []any
}

func collectOpenAIChatParts(parts []ContentPart) *openAIChatPartAcc {
	acc := &openAIChatPartAcc{}
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			acc.plainText.WriteString(p.Text)
			acc.textParts = append(acc.textParts, map[string]any{"type": "text", "text": p.Text})
		case PartImageURL:
			acc.hasMedia = true
			acc.textParts = append(acc.textParts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": p.URL}})
		case PartImageBase64:
			acc.hasMedia = true
			uri := "data:" + defaultMediaType(p.MediaType) + ";base64," + p.Data
			acc.textParts = append(acc.textParts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": uri}})
		case PartThinking:
			acc.reasoning.WriteString(p.Text)
		case PartToolUse:
			acc.toolCalls = append(acc.toolCalls, map[string]any{
				"id": EncodeToolID(p.ToolID, maxOpenAIToolID), "type": "function",
				"function": map[string]any{"name": p.ToolName, "arguments": defaultJSONArgs(p.ToolArgs)},
			})
		case PartToolResult:
		}
	}
	return acc
}

func applyOpenAIChatParams(out map[string]any, req *Request) {
	if req.MaxTokens > 0 {
		out["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		out["stop"] = req.Stop
	}
	applyOpenAIChatToolsAndOptions(out, req)
}

func applyOpenAIChatToolsAndOptions(out map[string]any, req *Request) {
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": t.Name, "description": t.Description, "parameters": defaultJSONSchema(t.Parameters),
				},
			})
		}
		out["tools"] = tools
	}
	if req.ToolChoice != nil {
		if req.ToolChoice.Mode == "tool" && req.ToolChoice.Name != "" {
			out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": req.ToolChoice.Name}}
		} else if req.ToolChoice.Mode != "" {
			out["tool_choice"] = req.ToolChoice.Mode
		}
	}
	if eff := EffectiveReasoningEffort(req.Thinking); eff != "" && eff != "none" {
		out["reasoning_effort"] = eff
	}
	if req.ResponseFormat != nil {
		out["response_format"] = req.ResponseFormat
	}
}
