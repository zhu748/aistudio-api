package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

var ErrNetworkEditUnsupported = errors.New("网络配置引用了 YAML 锚点、合并键或非映射值，请在 YAML 编辑器中修改")

// EditNetwork preserves YAML comments and unrelated references while updating
// direct network settings and comparing the optional editor revision.
func EditNetwork(baseRevision *string, updates map[string]any) (Snapshot, error) {
	return editNetwork(baseRevision, updates, false)
}

// EditReconnect checks the same visible field the user read, not unrelated YAML
// settings. Keep the compare, parse and atomic replacement under the write lock.
func EditReconnect(baseRevision string, seconds int) (Snapshot, error) {
	if seconds < 0 || seconds > 120 {
		return Snapshot{}, errors.New("disconnect_grace_seconds must be 0-120")
	}
	return editNetwork(&baseRevision, map[string]any{"disconnect_grace_seconds": seconds}, true)
}

// ReconnectRevision returns an empty receipt for configurations that need the
// raw editor. Absence of the field is itself a valid initial revision.
func (s Snapshot) ReconnectRevision() string {
	raw, revision := s.EditorYAML()
	if revision != s.Revision {
		return ""
	}
	if _, err := ParseYAML([]byte(raw)); err != nil {
		return ""
	}
	var syntax yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &syntax); err != nil {
		return ""
	}
	return reconnectFieldRevision(&syntax)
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

func editNetwork(baseRevision *string, updates map[string]any, reconnect bool) (Snapshot, error) {
	writeMu.Lock()
	defer writeMu.Unlock()

	path := ConfigFileResolution()
	raw, revision, err := readForWrite(path)
	if err != nil {
		return Snapshot{}, err
	}
	if !reconnect && baseRevision != nil && !matchesRevision(*baseRevision, revision) {
		return Snapshot{}, ErrConfigConflict
	}
	doc, err := ParseYAML(raw)
	if err != nil {
		if reconnect {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		return Snapshot{}, fmt.Errorf("failed to parse config.yaml: %w", err)
	}
	var syntax yaml.Node
	if err := yaml.Unmarshal(raw, &syntax); err != nil {
		return Snapshot{}, err
	}
	if reconnect {
		field := reconnectFieldRevision(&syntax)
		if field == "" {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		if !matchesRevision(*baseRevision, field) {
			return Snapshot{}, ErrConfigConflict
		}
	}
	standaloneComments := len(syntax.Content) == 0
	if standaloneComments {
		syntax = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := syntax.Content[0]
	if root.Kind != yaml.MappingNode || root.Anchor != "" {
		return Snapshot{}, ErrNetworkEditUnsupported
	}
	_, network := directYAMLSetting(root, "network")
	effective, _ := doc["network"].(map[string]any)
	if network == nil {
		if _, inherited := doc["network"]; inherited {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		network = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = append(root.Content, yamlStringKey("network"), network)
	}
	if network.Kind != yaml.MappingNode || network.Anchor != "" {
		return Snapshot{}, ErrNetworkEditUnsupported
	}
	keys := make([]string, 0, len(updates))
	for key := range updates {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	changed := false
	for _, key := range keys {
		index, before := directYAMLSetting(network, key)
		value, present := effective[key]
		if before == nil && present {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		if before != nil && (before.Kind != yaml.ScalarNode || before.Anchor != "") {
			return Snapshot{}, ErrNetworkEditUnsupported
		}
		if present && reflect.DeepEqual(value, updates[key]) {
			continue
		}
		var next yaml.Node
		if err := next.Encode(updates[key]); err != nil {
			return Snapshot{}, err
		}
		if before == nil {
			network.Content = append(network.Content, yamlStringKey(key), &next)
		} else {
			next.HeadComment, next.LineComment, next.FootComment = before.HeadComment, before.LineComment, before.FootComment
			network.Content[index] = &next
		}
		changed = true
	}
	if !changed {
		return Snapshot{Document: doc, Raw: string(raw), Revision: revision}, nil
	}
	var rendered bytes.Buffer
	enc := yaml.NewEncoder(&rendered)
	enc.SetIndent(2)
	if err := enc.Encode(&syntax); err != nil {
		return Snapshot{}, err
	}
	if err := enc.Close(); err != nil {
		return Snapshot{}, err
	}
	output := rendered.String()
	if strings.Contains(string(raw), "\r\n") && !strings.Contains(strings.ReplaceAll(string(raw), "\r\n", ""), "\n") {
		output = strings.ReplaceAll(output, "\n", "\r\n")
	}
	if standaloneComments && len(raw) > 0 {
		prefix := string(raw)
		if !strings.HasSuffix(prefix, "\n") {
			prefix += "\n"
		}
		output = prefix + output
	}
	saved, err := ParseYAML([]byte(output))
	if err != nil {
		return Snapshot{}, err
	}
	if json.Valid(raw) {
		data, err := json.Marshal(saved)
		if err != nil {
			return Snapshot{}, err
		}
		output = string(data)
	}
	if err := writeYAMLLocked(path, output); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Document: saved, Raw: output, Revision: yamlRevision([]byte(output))}, nil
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
