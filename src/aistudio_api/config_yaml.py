"""One safe configuration loader for the editor and all runtime readers."""

from __future__ import annotations

from typing import Any, cast

import yaml
from yaml.nodes import MappingNode, Node, SequenceNode

_MERGE = "tag:yaml.org,2002:merge"


class _PyYaml604ConfigLoader(yaml.SafeLoader):
    """Restore YAML 1.1 merge order without replacing PyYAML's flatten_mapping."""

    def __init__(self, stream):
        super().__init__(stream)
        self._merges: dict[MappingNode, tuple[list[Node], MappingNode]] = {}
        self._resolved: dict[MappingNode, dict] = {}

    def compose_mapping_node(self, anchor):
        node = super().compose_mapping_node(anchor)
        groups = [v for k, v in node.value if k.tag == _MERGE]
        if groups:
            # After construction the original << entries are no longer available.
            explicit = MappingNode(
                node.tag,
                [p for p in node.value if p[0].tag != _MERGE],
                node.start_mark,
                node.end_mark,
            )
            self._merges[node] = groups, explicit
        return node

    def construct_mapping(self, node, deep=False):
        if node in self._resolved:
            return self._resolved[node]
        native = super().construct_mapping(node, deep=deep)
        spec = self._merges.get(node)
        if spec is None:
            return native
        # Retain only merging maps and their sources, not every decoded mapping.
        # Seed the memo with SafeLoader's result for a self-referencing source.
        self._resolved[node] = native
        groups, explicit = spec
        result = {}
        for group in groups:
            sources = group.value if isinstance(group, SequenceNode) else [group]
            for source in reversed(sources):
                # The original construct_mapping above validates all source shapes.
                source = cast(MappingNode, source)
                if source not in self._resolved:
                    self._resolved[source] = self.construct_mapping(source, deep=deep)
                result.update(self._resolved[source])
        result.update(super().construct_mapping(explicit, deep=deep))
        self._resolved[node] = result
        return result


# https://github.com/yaml/pyyaml/issues/953. Do not patch PyYAML globally.
ConfigLoader = (
    _PyYaml604ConfigLoader if yaml.__version__ == "6.0.4" else yaml.SafeLoader
)


def load_config_yaml(text: str) -> Any:
    return yaml.load(text, Loader=ConfigLoader)
