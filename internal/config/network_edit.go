package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

var ErrNetworkEditUnsupported = errors.New("网络配置引用了 YAML 锚点、合并键或非映射值，请在 YAML 编辑器中修改")

// EditNetwork preserves YAML comments and unrelated references while updating
// direct network settings and comparing the optional editor revision.
func EditNetwork(baseRevision *string, updates map[string]any) (Snapshot, error) {
	return editSection("network", baseRevision, updates, nil)
}

// EditReconnect checks the same visible field the user read, not unrelated YAML
// settings. Keep the compare, parse and atomic replacement under the write lock.
func EditReconnect(baseRevision string, seconds int) (Snapshot, error) {
	if seconds < 0 || seconds > 120 {
		return Snapshot{}, errors.New("disconnect_grace_seconds must be 0-120")
	}
	return editSection("network", nil, map[string]any{"disconnect_grace_seconds": seconds}, &baseRevision)
}

// ReconnectRevision returns an empty receipt for configurations that need the
// raw editor. Absence of the field is itself a valid initial revision.
func (s Snapshot) ReconnectRevision() string {
	if s.source != nil {
		if s.source.invalidRevision != "" {
			return ""
		}
		if s.Raw == s.source.raw {
			return s.source.reconnectRevision
		}
	}
	// Direct edit receipts are returned before a new file generation is read.
	_, syntax, err := decodeYAML([]byte(s.Raw))
	if err != nil {
		return ""
	}
	return reconnectFieldRevision(syntax)
}

func reconnectFieldRevision(syntax *yaml.Node) string {
	const missing = "disconnect_grace_seconds:absent"
	if len(syntax.Content) == 0 {
		return yamlRevision([]byte(missing))
	}
	root := syntax.Content[0]
	if root.Kind != yaml.MappingNode {
		return ""
	}
	// Do not republish a shared scalar or a YAML merge through the simple card.
	pending := []*yaml.Node{root}
	for len(pending) > 0 {
		n := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if n.Anchor != "" || n.Kind == yaml.AliasNode || n.Tag == "!!merge" {
			return ""
		}
		pending = append(pending, n.Content...)
	}
	_, network := directYAMLSetting(root, "network")
	if network == nil {
		return yamlRevision([]byte(missing))
	}
	if network.Kind != yaml.MappingNode {
		return ""
	}
	_, value := directYAMLSetting(network, "disconnect_grace_seconds")
	if value == nil {
		return yamlRevision([]byte(missing))
	}
	if value.Kind != yaml.ScalarNode || strings.ContainsAny(value.Value, "\r\n") {
		return ""
	}
	return yamlRevision([]byte(fmt.Sprintf("disconnect_grace_seconds:%s:%d:%s", value.Tag, value.Style, value.Value)))
}

// editSection updates direct scalar settings without reserializing the entire
// document from a map. Shared or inherited values require the raw editor.
func editSection(section string, baseRevision *string, updates map[string]any, reconnectRevision *string) (Snapshot, error) {
	writeMu.Lock()
	defer writeMu.Unlock()

	path := ConfigFileResolution()
	raw, revision, err := readForWrite(path, baseRevision)
	if err != nil {
		return Snapshot{}, err
	}
	doc, syntax, err := decodeYAML(raw)
	if err != nil {
		if reconnectRevision != nil {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		return Snapshot{}, fmt.Errorf("failed to parse config.yaml: %w", err)
	}
	if reconnectRevision != nil {
		field := reconnectFieldRevision(syntax)
		if field == "" {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		if !matchesRevision(*reconnectRevision, field) {
			return Snapshot{}, ErrConfigConflict
		}
	}
	standaloneComments := len(syntax.Content) == 0
	if standaloneComments {
		syntax = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	unsupported := ErrNetworkEditUnsupported
	switch section {
	case "logging":
		unsupported = errors.New("日志配置引用了 YAML 锚点、合并键或非映射值，请在 YAML 编辑器中修改")
	case "cookie_keepalive":
		unsupported = fmt.Errorf("Cookie 保活配置引用了 YAML 锚点、合并键或非映射值，请在 YAML 编辑器中修改: %w", ErrNetworkEditUnsupported)
	}
	root := syntax.Content[0]
	if root.Kind != yaml.MappingNode || root.Anchor != "" {
		return Snapshot{}, unsupported
	}
	_, block := directYAMLSetting(root, section)
	effective, _ := doc[section].(map[string]any)
	if block == nil {
		if _, inherited := doc[section]; inherited {
			return Snapshot{}, unsupported
		}
		block = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = append(root.Content, yamlStringKey(section), block)
	}
	if block.Kind != yaml.MappingNode || block.Anchor != "" {
		return Snapshot{}, unsupported
	}
	changed := false
	for _, key := range slices.Sorted(maps.Keys(updates)) {
		index, before := directYAMLSetting(block, key)
		value, present := effective[key]
		if before == nil && present {
			return Snapshot{}, unsupported
		}
		if before != nil && (before.Kind != yaml.ScalarNode || before.Anchor != "") {
			return Snapshot{}, unsupported
		}
		if present && reflect.DeepEqual(value, updates[key]) {
			continue
		}
		var next yaml.Node
		if err := next.Encode(updates[key]); err != nil {
			return Snapshot{}, err
		}
		if before == nil {
			block.Content = append(block.Content, yamlStringKey(key), &next)
		} else {
			next.HeadComment, next.LineComment, next.FootComment = before.HeadComment, before.LineComment, before.FootComment
			block.Content[index] = &next
		}
		changed = true
	}
	if !changed {
		return Snapshot{Document: doc, Raw: string(raw), Revision: revision}, nil
	}
	encoded, err := renderSection(raw, syntax, standaloneComments, section, updates)
	if err != nil {
		return Snapshot{}, err
	}
	saved, err := ParseYAML(encoded)
	if err != nil {
		return Snapshot{}, err
	}
	if err := writeYAMLLocked(path, encoded); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Document: saved, Raw: string(encoded), Revision: yamlRevision(encoded)}, nil
}

// decodeJSONDocument preserves number literals in a JSON settings file during edits.
func decodeJSONDocument(raw []byte, doc *map[string]any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(doc)
}

func renderSection(raw []byte, syntax *yaml.Node, standaloneComments bool, section string, updates map[string]any) ([]byte, error) {
	if json.Valid(raw) {
		var doc map[string]any
		if err := decodeJSONDocument(raw, &doc); err != nil {
			return nil, err
		}
		block, ok := doc[section].(map[string]any)
		if !ok {
			block = make(map[string]any, len(updates))
			doc[section] = block
		}
		maps.Copy(block, updates)
		return json.Marshal(doc)
	}
	var rendered bytes.Buffer
	enc := yaml.NewEncoder(&rendered)
	enc.SetIndent(2)
	if err := enc.Encode(syntax); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	output := rendered.String()
	newline := "\n"
	if crlf := bytes.Count(raw, []byte("\r\n")); crlf > 0 && crlf == bytes.Count(raw, []byte("\n")) {
		newline = "\r\n"
		output = strings.ReplaceAll(output, "\n", newline)
	}
	if standaloneComments && len(raw) > 0 {
		prefix := string(raw)
		if !strings.HasSuffix(prefix, "\n") {
			prefix += newline
		}
		output = prefix + output
	}
	return []byte(output), nil
}

func directYAMLSetting(mapping *yaml.Node, name string) (int, *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i]
		if key.Kind == yaml.ScalarNode && key.Tag == "!!str" && key.Value == name {
			return i + 1, mapping.Content[i+1]
		}
	}
	return -1, nil
}

func yamlStringKey(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}
