package config

import (
	"bytes"
	"os"

	"go.yaml.in/yaml/v3"

	"github.com/futuretea/tea-ai/internal/paths"
)

// marshalPreservingComments updates an existing YAML document in place via
// yaml.Node so user comments and key ordering are preserved, round-trip
// verifying the rendered bytes and safely falling back to 2-space YAML encoding.
func marshalPreservingComments(path string, cfg *Config) ([]byte, error) {
	fallback, err := encodeYAML2Space(cfg)
	if err != nil {
		return nil, err
	}
	if merged, ok := tryMergeExistingComments(path, fallback); ok {
		return merged, nil
	}
	return fallback, nil
}

func encodeYAML2Space(cfg *Config) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func tryMergeExistingComments(path string, fallback []byte) ([]byte, bool) {
	if paths.RefuseSymlink(path) != nil {
		return nil, false
	}
	existing, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(existing)) == 0 {
		return nil, false
	}
	var oldDoc, newDoc yaml.Node
	if yaml.Unmarshal(existing, &oldDoc) != nil || yaml.Unmarshal(fallback, &newDoc) != nil {
		return nil, false
	}
	if !mergeMappingDocs(&oldDoc, &newDoc) {
		return nil, false
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if enc.Encode(&oldDoc) != nil {
		return nil, false
	}
	_ = enc.Close()
	candidate := buf.Bytes()
	if _, err := decodeYAML(candidate); err != nil {
		return nil, false
	}
	return candidate, true
}

func mergeMappingDocs(dstDoc, srcDoc *yaml.Node) bool {
	if dstDoc.Kind != yaml.DocumentNode || srcDoc.Kind != yaml.DocumentNode {
		return false
	}
	if len(dstDoc.Content) == 0 || len(srcDoc.Content) == 0 {
		return false
	}
	dstRoot, srcRoot := dstDoc.Content[0], srcDoc.Content[0]
	if dstRoot.Kind != yaml.MappingNode || srcRoot.Kind != yaml.MappingNode {
		return false
	}
	mergeMappingNode(dstRoot, srcRoot)
	return true
}

func mergeMappingNode(dst, src *yaml.Node) {
	srcMap := mappingIndex(src)
	kept := make([]*yaml.Node, 0, len(src.Content))
	seen := make(map[string]struct{}, len(srcMap))

	for i := 0; i+1 < len(dst.Content); i += 2 {
		kNode, vNode := dst.Content[i], dst.Content[i+1]
		newVal, ok := srcMap[kNode.Value]
		if !ok {
			continue
		}
		seen[kNode.Value] = struct{}{}
		mergeValueNode(vNode, newVal)
		kept = append(kept, kNode, vNode)
	}
	for i := 0; i+1 < len(src.Content); i += 2 {
		kNode, vNode := src.Content[i], src.Content[i+1]
		if _, exists := seen[kNode.Value]; exists {
			continue
		}
		kept = append(kept, kNode, vNode)
	}
	dst.Content = kept
}

func mergeValueNode(dst, src *yaml.Node) {
	if dst.Kind == yaml.MappingNode && src.Kind == yaml.MappingNode {
		mergeMappingNode(dst, src)
		return
	}
	head, line, foot := dst.HeadComment, dst.LineComment, dst.FootComment
	*dst = *src
	if dst.HeadComment == "" {
		dst.HeadComment = head
	}
	if dst.LineComment == "" {
		dst.LineComment = line
	}
	if dst.FootComment == "" {
		dst.FootComment = foot
	}
}

func mappingIndex(m *yaml.Node) map[string]*yaml.Node {
	idx := make(map[string]*yaml.Node, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		idx[m.Content[i].Value] = m.Content[i+1]
	}
	return idx
}
