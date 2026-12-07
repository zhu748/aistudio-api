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
	writeMu.Lock()
	defer writeMu.Unlock()

	path := ConfigFileResolution()
	raw, revision, err := readForWrite(path)
	if err != nil {
		return Snapshot{}, err
	}
	if baseRevision != nil && *baseRevision != "" && *baseRevision != revision {
		return Snapshot{}, ErrConfigConflict
	}
	doc, err := ParseYAML(raw)
	if err != nil {
		return Snapshot{}, fmt.Errorf("failed to parse config.yaml: %w", err)
	}
	var syntax yaml.Node
	if err := yaml.Unmarshal(raw, &syntax); err != nil {
		return Snapshot{}, err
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
