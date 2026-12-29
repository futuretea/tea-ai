package ir

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ParseOpenAIResponsesRequest decodes an OpenAI Responses API JSON request into star IR.
func ParseOpenAIResponsesRequest(body []byte) (*Request, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse openai responses request: %w", err)
	}
	req := &Request{
		Model:       strVal(raw["model"]),
		Stream:      boolVal(raw["stream"]),
		MaxTokens:   intFromAny(raw["max_output_tokens"]),
		Temperature: optFloat(raw["temperature"]),
		TopP:        optFloat(raw["top_p"]),
		ToolChoice:  parseOpenAIToolChoice(raw["tool_choice"]),
		Tools:       parseResponsesTools(raw["tools"]),
	}
	if inst := strVal(raw["instructions"]); inst != "" {
		req.System = append(req.System, SystemPart{Text: inst})
	}
	if r, ok := raw["reasoning"].(map[string]any); ok {
		if eff := strVal(r["effort"]); eff != "" {
			req.Thinking = parseThinkingDirective(strings.ToLower(eff))
		}
	}
	parseResponsesInput(raw["input"], req)
	return req, nil
}

func parseResponsesInput(raw any, req *Request) {
	if s, ok := raw.(string); ok {
		if s != "" {
			req.Messages = append(req.Messages, Message{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: s}}})
		}
		return
	}
	items, ok := raw.([]any)
	if !ok {
		return
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch strVal(m["type"]) {
		case "function_call":
			appendAssistantPart(req, ContentPart{
				Kind:     PartToolUse,
				ToolID:   DecodeToolID(strVal(m["call_id"])),
				ToolName: strVal(m["name"]),
				ToolArgs: defaultJSONArgs(strVal(m["arguments"])),
			})
		case "function_call_output":
			req.Messages = append(req.Messages, Message{
				Role: "tool",
				Parts: []ContentPart{{
					Kind:   PartToolResult,
					ToolID: DecodeToolID(strVal(m["call_id"])),
					Text:   extractPlainText(m["output"]),
				}},
			})
		case "reasoning":
			if txt := extractResponsesSummary(m["summary"]); txt != "" {
				appendAssistantPart(req, ContentPart{Kind: PartThinking, Text: txt, Issuer: "openai"})
			}
		default:
			parseResponsesRoleMessage(m, req)
		}
	}
}

func parseResponsesRoleMessage(m map[string]any, req *Request) {
	role := strVal(m["role"])
	if role == "" {
		return
	}
	if role == "system" || role == "developer" {
		if txt := extractPlainText(m["content"]); txt != "" {
			if len(req.Messages) == 0 {
				req.System = append(req.System, SystemPart{Text: txt})
			} else {
				req.Messages = append(req.Messages, Message{Role: "system", Parts: []ContentPart{{Kind: PartText, Text: txt}}})
			}
		}
		return
	}
	parts := parseResponsesContentParts(m["content"])
	if len(parts) == 0 {
		return
	}
	if role == "assistant" {
		for _, p := range parts {
			appendAssistantPart(req, p)
		}
		return
	}
	req.Messages = append(req.Messages, Message{Role: role, Parts: parts})
}

func parseResponsesContentParts(raw any) []ContentPart {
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
		case "input_text", "output_text", "text":
			if txt := strVal(m["text"]); txt != "" {
				out = append(out, ContentPart{Kind: PartText, Text: txt})
			}
		case "input_image":
			if p, ok := parseOpenAIImagePart(m["image_url"]); ok {
				out = append(out, p)
			}
		}
	}
	return out
}

func parseResponsesTools(raw any) []ToolDef {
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
		if fn, ok := m["function"].(map[string]any); ok {
			params, _ := fn["parameters"].(map[string]any)
			out = append(out, ToolDef{Name: strVal(fn["name"]), Description: strVal(fn["description"]), Parameters: params})
			continue
		}
		if name := strVal(m["name"]); name != "" {
			params, _ := m["parameters"].(map[string]any)
			out = append(out, ToolDef{Name: name, Description: strVal(m["description"]), Parameters: params})
		}
	}
	return out
}

// BuildOpenAIResponsesRequest encodes star IR into an OpenAI Responses API JSON request.
func BuildOpenAIResponsesRequest(req *Request) ([]byte, error) {
	aligned := AlignMessages(req.Messages, "openai", false)
	input := make([]any, 0, len(aligned))
	for _, m := range aligned {
		input = append(input, buildResponsesInputItems(m)...)
	}
	out := map[string]any{"model": req.Model, "input": input, "stream": req.Stream}
	if inst := joinSystemParts(req.System); inst != "" {
		out["instructions"] = inst
	}
	if req.MaxTokens > 0 {
		out["max_output_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	applyResponsesToolsAndOptions(out, req)
	return json.Marshal(out)
}

func applyResponsesToolsAndOptions(out map[string]any, req *Request) {
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function", "name": t.Name, "description": t.Description,
				"parameters": defaultJSONSchema(t.Parameters),
			})
		}
		out["tools"] = tools
	}
	if req.ToolChoice != nil {
		if req.ToolChoice.Mode == "tool" && req.ToolChoice.Name != "" {
			out["tool_choice"] = map[string]any{"type": "function", "name": req.ToolChoice.Name}
		} else if req.ToolChoice.Mode != "" {
			out["tool_choice"] = req.ToolChoice.Mode
		}
	}
	if eff := EffectiveReasoningEffort(req.Thinking); eff != "" && eff != "none" {
		out["reasoning"] = map[string]any{"effort": eff}
	}
}

func buildResponsesInputItems(m Message) []any {
	if m.Role == "tool" {
		return buildResponsesToolOutputs(m.Parts)
	}
	textType := "input_text"
	if m.Role == "assistant" {
		textType = "output_text"
	}
	content, extra := splitResponsesMessageParts(m.Parts, textType)
	var items []any
	if len(content) > 0 {
		items = append(items, map[string]any{"type": "message", "role": m.Role, "content": content})
	}
	return append(items, extra...)
}

func buildResponsesToolOutputs(parts []ContentPart) []any {
	var out []any
	for _, p := range parts {
		if p.Kind == PartToolResult {
			out = append(out, map[string]any{
				"type": "function_call_output", "call_id": EncodeToolID(p.ToolID, maxOpenAIToolID), "output": p.Text,
			})
		}
	}
	return out
}

func splitResponsesMessageParts(parts []ContentPart, textType string) ([]any, []any) {
	var content, extra []any
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			content = append(content, map[string]any{"type": textType, "text": p.Text})
		case PartImageURL:
			content = append(content, map[string]any{"type": "input_image", "image_url": p.URL})
		case PartImageBase64:
			uri := "data:" + defaultMediaType(p.MediaType) + ";base64," + p.Data
			content = append(content, map[string]any{"type": "input_image", "image_url": uri})
		case PartToolUse:
			extra = append(extra, map[string]any{
				"type": "function_call", "call_id": EncodeToolID(p.ToolID, maxOpenAIToolID),
				"name": p.ToolName, "arguments": defaultJSONArgs(p.ToolArgs),
			})
		case PartThinking, PartToolResult:
		}
	}
	return content, extra
}

// DecodeOpenAIResponsesResponse decodes a non-streaming OpenAI Responses JSON payload into star IR.
func DecodeOpenAIResponsesResponse(body []byte) (*Response, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode openai responses response: %w", err)
	}
	res := &Response{
		ID:         strVal(raw["id"]),
		Model:      strVal(raw["model"]),
		StopReason: "end_turn",
		Usage:      decodeResponsesUsage(raw["usage"]),
	}
	if outputs, ok := raw["output"].([]any); ok {
		for _, item := range outputs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strVal(m["type"]) {
			case "message":
				res.Parts = append(res.Parts, parseResponsesContentParts(m["content"])...)
			case "reasoning":
				if txt := extractResponsesSummary(m["summary"]); txt != "" {
					res.Parts = append(res.Parts, ContentPart{Kind: PartThinking, Text: txt, Issuer: "openai"})
				}
			case "function_call":
				res.StopReason = "tool_use"
				res.Parts = append(res.Parts, ContentPart{
					Kind:     PartToolUse,
					ToolID:   DecodeToolID(strVal(m["call_id"])),
					ToolName: strVal(m["name"]),
					ToolArgs: defaultJSONArgs(strVal(m["arguments"])),
				})
			}
		}
	}
	if strVal(raw["status"]) == "incomplete" {
		res.StopReason = "max_tokens"
	}
	return res, nil
}

// EncodeOpenAIResponsesResponse encodes star IR Response into OpenAI Responses JSON.
func EncodeOpenAIResponsesResponse(res *Response) ([]byte, error) {
	output := make([]any, 0, len(res.Parts))
	var msgContent []any
	for _, p := range res.Parts {
		switch p.Kind {
		case PartThinking:
			if p.Text != "" {
				output = append(output, map[string]any{
					"type":    "reasoning",
					"summary": []any{map[string]any{"type": "summary_text", "text": p.Text}},
				})
			}
		case PartText:
			msgContent = append(msgContent, map[string]any{"type": "output_text", "text": p.Text})
		case PartToolUse:
			output = append(output, map[string]any{
				"type":      "function_call",
				"call_id":   EncodeToolID(p.ToolID, maxOpenAIToolID),
				"name":      p.ToolName,
				"arguments": defaultJSONArgs(p.ToolArgs),
			})
		case PartImageURL, PartImageBase64, PartToolResult:
		}
	}
	if len(msgContent) > 0 {
		output = append([]any{map[string]any{"type": "message", "role": "assistant", "status": "completed", "content": msgContent}}, output...)
	}
	status := "completed"
	if res.StopReason == "max_tokens" {
		status = "incomplete"
	}
	payload := map[string]any{
		"id":     defaultRespID(res.ID, "resp_"),
		"object": "response",
		"status": status,
		"model":  res.Model,
		"output": output,
		"usage":  encodeResponsesUsage(res.Usage),
	}
	return json.Marshal(payload)
}

func decodeResponsesUsage(raw any) Usage {
	u, ok := raw.(map[string]any)
	if !ok {
		return Usage{}
	}
	inTotal := int64(intFromAny(u["input_tokens"]))
	out := int64(intFromAny(u["output_tokens"]))
	var cached, reasoning int64
	if id, ok := u["input_tokens_details"].(map[string]any); ok {
		cached = int64(intFromAny(id["cached_tokens"]))
	}
	if od, ok := u["output_tokens_details"].(map[string]any); ok {
		reasoning = int64(intFromAny(od["reasoning_tokens"]))
	}
	return Usage{InputTokens: max(inTotal-cached, 0), OutputTokens: out, CacheReadTokens: cached, ReasoningTokens: reasoning}
}

func encodeResponsesUsage(u Usage) map[string]any {
	inTotal := u.InputTokens + u.CacheReadTokens
	out := map[string]any{
		"input_tokens":  inTotal,
		"output_tokens": u.OutputTokens,
		"total_tokens":  inTotal + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		out["input_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadTokens}
	}
	if u.ReasoningTokens > 0 {
		out["output_tokens_details"] = map[string]any{"reasoning_tokens": u.ReasoningTokens}
	}
	return out
}

func extractResponsesSummary(raw any) string {
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			sb.WriteString(strVal(m["text"]))
		}
	}
	return sb.String()
}

func appendAssistantPart(req *Request, part ContentPart) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "assistant" {
		req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, part)
		return
	}
	req.Messages = append(req.Messages, Message{Role: "assistant", Parts: []ContentPart{part}})
}
