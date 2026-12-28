package ir

import (
	"encoding/json"
	"fmt"
	"strings"
)

const defaultAnthropicMaxTokens = 8192

// ParseAnthropicRequest decodes an Anthropic Messages API JSON request into star IR.
func ParseAnthropicRequest(body []byte) (*Request, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse anthropic request: %w", err)
	}
	req := &Request{
		Model:       strVal(raw["model"]),
		Stream:      boolVal(raw["stream"]),
		MaxTokens:   intFromAny(raw["max_tokens"]),
		Temperature: optFloat(raw["temperature"]),
		TopP:        optFloat(raw["top_p"]),
		Stop:        parseStopField(raw["stop_sequences"]),
		System:      parseAnthropicSystem(raw["system"]),
		Tools:       parseAnthropicTools(raw["tools"]),
		ToolChoice:  parseAnthropicToolChoice(raw["tool_choice"]),
		Thinking:    parseAnthropicThinking(raw["thinking"]),
	}
	if msgs, ok := raw["messages"].([]any); ok {
		for _, item := range msgs {
			if m, ok := item.(map[string]any); ok {
				req.Messages = append(req.Messages, parseAnthropicMessage(m)...)
			}
		}
	}
	return req, nil
}

func parseAnthropicSystem(raw any) []SystemPart {
	if s, ok := raw.(string); ok {
		if s == "" {
			return nil
		}
		return []SystemPart{{Text: s}}
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []SystemPart
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if txt := strVal(m["text"]); txt != "" {
			out = append(out, SystemPart{Text: txt, CacheControl: parseCacheControl(m["cache_control"])})
		}
	}
	return out
}

func parseAnthropicMessage(m map[string]any) []Message {
	role := strVal(m["role"])
	if s, ok := m["content"].(string); ok {
		if s == "" {
			return nil
		}
		return []Message{{Role: role, Parts: []ContentPart{{Kind: PartText, Text: s}}}}
	}
	blocks, ok := m["content"].([]any)
	if !ok {
		return nil
	}
	var toolResults []ContentPart
	var regular []ContentPart
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		part, ok := parseAnthropicBlock(bm)
		if !ok {
			continue
		}
		if part.Kind == PartToolResult {
			toolResults = append(toolResults, part)
		} else {
			regular = append(regular, part)
		}
	}
	var out []Message
	if len(toolResults) > 0 {
		out = append(out, Message{Role: "tool", Parts: toolResults})
	}
	if len(regular) > 0 {
		out = append(out, Message{Role: role, Parts: regular})
	}
	return out
}

func parseAnthropicBlock(bm map[string]any) (ContentPart, bool) {
	cc := parseCacheControl(bm["cache_control"])
	switch strVal(bm["type"]) {
	case "text":
		return ContentPart{Kind: PartText, Text: strVal(bm["text"]), CacheControl: cc}, true
	case "thinking":
		return ContentPart{
			Kind: PartThinking, Text: strVal(bm["thinking"]),
			Signature: strVal(bm["signature"]), Issuer: "anthropic",
		}, true
	case "image":
		if src, ok := bm["source"].(map[string]any); ok {
			if strVal(src["type"]) == "base64" {
				return ContentPart{Kind: PartImageBase64, MediaType: strVal(src["media_type"]), Data: strVal(src["data"]), CacheControl: cc}, true
			}
			if u := strVal(src["url"]); u != "" {
				return ContentPart{Kind: PartImageURL, URL: u, CacheControl: cc}, true
			}
		}
	case "tool_use":
		args, _ := json.Marshal(bm["input"])
		return ContentPart{
			Kind: PartToolUse, ToolID: DecodeToolID(strVal(bm["id"])),
			ToolName: strVal(bm["name"]), ToolArgs: defaultJSONArgs(string(args)), CacheControl: cc,
		}, true
	case "tool_result":
		return ContentPart{
			Kind: PartToolResult, ToolID: DecodeToolID(strVal(bm["tool_use_id"])),
			Text: extractPlainText(bm["content"]), IsError: boolVal(bm["is_error"]), CacheControl: cc,
		}, true
	}
	return ContentPart{}, false
}

func parseAnthropicTools(raw any) []ToolDef {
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
		schema, _ := m["input_schema"].(map[string]any)
		out = append(out, ToolDef{
			Name:         strVal(m["name"]),
			Description:  strVal(m["description"]),
			Parameters:   schema,
			CacheControl: parseCacheControl(m["cache_control"]),
		})
	}
	return out
}

func parseAnthropicToolChoice(raw any) *ToolChoice {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	switch strVal(m["type"]) {
	case "auto":
		return &ToolChoice{Mode: "auto"}
	case "any":
		return &ToolChoice{Mode: "required"}
	case "none":
		return &ToolChoice{Mode: "none"}
	case "tool":
		return &ToolChoice{Mode: "tool", Name: strVal(m["name"])}
	default:
		return nil
	}
}

func parseAnthropicThinking(raw any) *ThinkingSpec {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	switch strVal(m["type"]) {
	case "disabled":
		return &ThinkingSpec{Mode: ThinkingNone}
	case "enabled":
		budget := intFromAny(m["budget_tokens"])
		if budget > 0 {
			return &ThinkingSpec{Mode: ThinkingBudget, Budget: budget}
		}
		return &ThinkingSpec{Mode: ThinkingLevel, Level: "medium"}
	default:
		return nil
	}
}

// BuildAnthropicRequest encodes star IR into an Anthropic Messages API JSON
// request, enforcing valid cache_control host rules and <=4 breakpoints.
func BuildAnthropicRequest(req *Request) ([]byte, error) {
	aligned := AlignMessages(req.Messages, "anthropic", true)
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = defaultAnthropicMaxTokens
	}
	out := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTok,
		"stream":     req.Stream,
		"messages":   buildAnthropicMessages(aligned),
	}
	if len(req.System) > 0 {
		sys := make([]any, 0, len(req.System))
		for _, s := range req.System {
			if strings.TrimSpace(s.Text) == "" {
				continue
			}
			block := map[string]any{"type": "text", "text": s.Text}
			if s.CacheControl != nil {
				block["cache_control"] = cacheControlMap(s.CacheControl)
			}
			sys = append(sys, block)
		}
		if len(sys) > 0 {
			out["system"] = sys
		}
	}
	applyAnthropicParams(out, req)
	EnforceAnthropicCacheControlRules(out)
	return json.Marshal(out)
}

func buildAnthropicMessages(msgs []Message) []any {
	out := make([]any, 0, len(msgs))
	for _, m := range msgs {
		role := m.Role
		if role == "tool" {
			role = "user"
		}
		blocks := buildAnthropicBlocks(m.Parts, true)
		if len(blocks) == 0 {
			continue
		}
		if n := len(out); n > 0 {
			if prev, ok := out[n-1].(map[string]any); ok && prev["role"] == role {
				prevBlocks := prev["content"].([]any)
				prev["content"] = append(prevBlocks, blocks...)
				continue
			}
		}
		out = append(out, map[string]any{"role": role, "content": blocks})
	}
	return out
}

func buildAnthropicBlocks(parts []ContentPart, forRequest bool) []any {
	var blocks []any
	for _, p := range parts {
		if b, ok := buildAnthropicBlock(p, forRequest); ok {
			blocks = append(blocks, b)
		}
	}
	return blocks
}

func buildAnthropicBlock(p ContentPart, forRequest bool) (map[string]any, bool) {
	switch p.Kind {
	case PartText:
		return buildAnthropicTextBlock(p)
	case PartThinking:
		return buildAnthropicThinkingBlock(p, forRequest)
	case PartImageBase64:
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type": "base64", "media_type": defaultMediaType(p.MediaType), "data": p.Data,
			},
		}, true
	case PartImageURL:
		return map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": p.URL}}, true
	case PartToolUse:
		return buildAnthropicToolUseBlock(p), true
	case PartToolResult:
		return buildAnthropicToolResultBlock(p), true
	default:
		return nil, false
	}
}

func buildAnthropicTextBlock(p ContentPart) (map[string]any, bool) {
	if p.Text == "" {
		return nil, false
	}
	b := map[string]any{"type": "text", "text": p.Text}
	if p.CacheControl != nil && strings.TrimSpace(p.Text) != "" {
		b["cache_control"] = cacheControlMap(p.CacheControl)
	}
	return b, true
}

func buildAnthropicThinkingBlock(p ContentPart, forRequest bool) (map[string]any, bool) {
	if p.Text == "" && p.Signature == "" {
		return nil, false
	}
	sig := p.Signature
	if p.Issuer != "" && p.Issuer != "anthropic" {
		sig = ""
	}
	if forRequest && sig == "" {
		// Real Anthropic API rejects unsigned or cross-vendor thinking blocks with 400.
		return nil, false
	}
	// Never attach cache_control to thinking blocks.
	return map[string]any{"type": "thinking", "thinking": p.Text, "signature": sig}, true
}

func buildAnthropicToolUseBlock(p ContentPart) map[string]any {
	inp := unmarshalJSONObjectArgs(p.ToolArgs)
	b := map[string]any{"type": "tool_use", "id": EncodeToolID(p.ToolID, maxSafeToolID), "name": p.ToolName, "input": inp}
	if p.CacheControl != nil {
		b["cache_control"] = cacheControlMap(p.CacheControl)
	}
	return b
}

func buildAnthropicToolResultBlock(p ContentPart) map[string]any {
	b := map[string]any{"type": "tool_result", "tool_use_id": EncodeToolID(p.ToolID, maxSafeToolID), "content": p.Text}
	if p.IsError {
		b["is_error"] = true
	}
	if p.CacheControl != nil {
		b["cache_control"] = cacheControlMap(p.CacheControl)
	}
	return b
}

func applyAnthropicParams(out map[string]any, req *Request) {
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		out["stop_sequences"] = req.Stop
	}
	applyAnthropicToolsAndChoice(out, req)
	if req.Thinking != nil {
		applyThinkingAnthropic(out, req.Thinking)
	}
}

func applyAnthropicToolsAndChoice(out map[string]any, req *Request) {
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tm := map[string]any{
				"name": t.Name, "description": t.Description,
				"input_schema": defaultJSONSchema(t.Parameters),
			}
			if t.CacheControl != nil {
				tm["cache_control"] = cacheControlMap(t.CacheControl)
			}
			tools = append(tools, tm)
		}
		out["tools"] = tools
	}
	if tc := buildAnthropicToolChoice(req.ToolChoice); tc != nil {
		out["tool_choice"] = tc
	}
}

func buildAnthropicToolChoice(tc *ToolChoice) map[string]any {
	if tc == nil {
		return nil
	}
	switch tc.Mode {
	case "auto":
		return map[string]any{"type": "auto"}
	case "required":
		return map[string]any{"type": "any"}
	case "none":
		return map[string]any{"type": "none"}
	case "tool":
		if tc.Name != "" {
			return map[string]any{"type": "tool", "name": tc.Name}
		}
	}
	return nil
}
