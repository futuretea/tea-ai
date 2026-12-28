package protocol

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// PayloadRules configures lightweight final outbound JSON mutations applied
// after model rewriting or star-IR translation.
type PayloadRules struct {
	Default  map[string]any
	Override map[string]any
	Filter   []string
}

func (r PayloadRules) IsEmpty() bool {
	return len(r.Default) == 0 && len(r.Override) == 0 && len(r.Filter) == 0
}

// ApplyPayloadRules applies default (set if absent), override (force set),
// and filter (delete dot-path) rules onto a JSON object payload. Values are
// deep-cloned and map keys sorted so shared config snapshots are never mutated
// and overlapping dot-paths execute deterministically.
func ApplyPayloadRules(body []byte, rules PayloadRules) ([]byte, error) {
	if rules.IsEmpty() || len(bytes.TrimSpace(body)) == 0 {
		return body, nil
	}
	root, ok := decodePayloadObject(body)
	if !ok {
		return body, nil
	}
	for _, path := range sortedMapKeys(rules.Default) {
		setDotPath(root, path, deepCloneValue(rules.Default[path]), false)
	}
	for _, path := range sortedMapKeys(rules.Override) {
		setDotPath(root, path, deepCloneValue(rules.Override[path]), true)
	}
	for _, path := range rules.Filter {
		deleteDotPath(root, path)
	}
	return json.Marshal(root)
}

func decodePayloadObject(body []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if dec.Decode(&root) != nil || root == nil {
		return nil, false
	}
	return root, true
}

func sortedMapKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func deepCloneValue(v any) any {
	switch node := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(node))
		for k, child := range node {
			cp[k] = deepCloneValue(child)
		}
		return cp
	case []any:
		cp := make([]any, len(node))
		for i, item := range node {
			cp[i] = deepCloneValue(item)
		}
		return cp
	default:
		return v
	}
}

func setDotPath(root map[string]any, dotPath string, val any, overwrite bool) {
	parts := splitCleanDotPath(dotPath)
	if len(parts) == 0 {
		return
	}
	cur := root
	for _, seg := range parts[:len(parts)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			if _, exists := cur[seg]; exists && !overwrite {
				return
			}
			next = make(map[string]any)
			cur[seg] = next
		}
		cur = next
	}
	leaf := parts[len(parts)-1]
	if !overwrite {
		if existing, exists := cur[leaf]; exists && existing != nil {
			return
		}
	}
	cur[leaf] = val
}

func deleteDotPath(root map[string]any, dotPath string) {
	parts := splitCleanDotPath(dotPath)
	if len(parts) == 0 {
		return
	}
	cur := root
	for _, seg := range parts[:len(parts)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	delete(cur, parts[len(parts)-1])
}

func splitCleanDotPath(dotPath string) []string {
	trimmed := strings.TrimSpace(dotPath)
	if trimmed == "" {
		return nil
	}
	raw := strings.Split(trimmed, ".")
	for _, p := range raw {
		if strings.TrimSpace(p) == "" {
			return nil
		}
	}
	return raw
}
