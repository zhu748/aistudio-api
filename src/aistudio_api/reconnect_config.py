"""The single persisted grace window. Never serialize the whole config to edit it."""

from __future__ import annotations

import hashlib
import os
import re
import stat
import tempfile
from dataclasses import dataclass
from functools import lru_cache
from pathlib import Path
from typing import Literal, TypeGuard, cast

import yaml
from typing_extensions import TypedDict
from yaml.nodes import MappingNode, Node, ScalarNode, SequenceNode
from yaml.tokens import AliasToken, AnchorToken

from aistudio_api.config_yaml import ConfigLoader, load_config_yaml

KEY = "disconnect_grace_seconds"
DEFAULT_SECONDS = 30
MAX_SECONDS = 120
RANGE_ERROR = f"network.{KEY} 必须是 0–{MAX_SECONDS} 的整数"
EDITOR_ERROR = "无法安全定位断线宽限期；请检查 config.yaml 原文中的结构、重复键或别名"
_TAG = "tag:yaml.org,2002:"


class GraceConfig(TypedDict):
    disconnect_grace_seconds: int
    source: Literal["default", "yaml", "invalid"]
    base_revision: str | None


class GraceConflict(ValueError):
    pass


def valid_seconds(value: object) -> TypeGuard[int]:
    return type(value) is int and 0 <= value <= MAX_SECONDS


def _entries(mapping: MappingNode, name: str) -> list[Node]:
    return [
        v
        for k, v in mapping.value
        if isinstance(k, ScalarNode)
        and k.tag in (_TAG + "str", _TAG + "value")
        and k.value == name
    ]


def _field_candidates(mapping: MappingNode, name: str) -> list[Node]:
    # Direct keys win; within a YAML merge sequence the first source wins.
    # Follow only this key, visiting each inherited mapping at most once.
    todo = [mapping]
    seen: set[int] = set()
    while todo:
        node = todo.pop()
        if id(node) in seen:
            continue
        seen.add(id(node))
        matches = _entries(node, name)
        if matches:
            return matches
        for key, source in node.value:
            if key.tag == _TAG + "merge":
                sources = source.value if isinstance(source, SequenceNode) else [source]
                if not all(isinstance(s, MappingNode) for s in sources):
                    raise ValueError(EDITOR_ERROR)
                todo.extend(reversed(cast(list[MappingNode], sources)))
    return []


def _field(mapping: MappingNode, name: str) -> Node | None:
    matches = _field_candidates(mapping, name)
    if len(matches) > 1:
        raise ValueError(EDITOR_ERROR)
    return matches[0] if matches else None


def load_yaml_update(text: str) -> object:
    """Validate only the new field; leave all older document shapes alone."""
    loader = ConfigLoader(text)
    try:
        root = loader.get_single_node()
        if root is None:
            return None
        # Inspect the winning source before construction can hide a duplicate
        # network entry that contained an explicitly submitted grace setting.
        # Do not inspect lower-priority sources unambiguously shadowed by it.
        if isinstance(root, MappingNode):
            candidates = _field_candidates(root, "network")
            for network in candidates:
                if isinstance(network, MappingNode):
                    targets = _field_candidates(network, KEY)
                    if targets and (len(candidates) > 1 or len(targets) > 1):
                        raise ValueError(EDITOR_ERROR)
        try:
            parsed = loader.construct_document(root)
        except (
            KeyError,
            TypeError,
            IndexError,
            AttributeError,
            ValueError,
            OverflowError,
        ) as e:
            raise ValueError("YAML 字段值无效") from e
        net = parsed.get("network") if isinstance(parsed, dict) else None
        if isinstance(net, dict) and KEY in net and not valid_seconds(net[KEY]):
            raise ValueError(RANGE_ERROR)
        return parsed
    finally:
        loader.dispose()


@dataclass
class _Document:
    text: str
    data: dict[str, object]
    root: MappingNode | None
    network: MappingNode | None
    leaf: Node | None
    empty_at: int
    merged: bool = False

    @classmethod
    def parse(cls, text: str) -> _Document:
        # Take source marks before SafeLoader flattens mappings. One parser for
        # the source positions and the actual typed values (including YAML 1.1).
        loader = ConfigLoader(text)
        try:
            root = loader.get_single_node()
            if root is None:
                return cls(text, {}, None, None, None, len(text))
            if (
                isinstance(root, ScalarNode)
                and not root.value
                and root.start_mark.index == root.end_mark.index
            ):
                return cls(text, {}, None, None, None, root.start_mark.index)
            if not isinstance(root, MappingNode) or root.tag != _TAG + "map":
                raise ValueError(EDITOR_ERROR)
            network = _field(root, "network")
            if network is not None and (
                not isinstance(network, MappingNode) or network.tag != _TAG + "map"
            ):
                raise ValueError(EDITOR_ERROR)
            leaf = _field(network, KEY) if network else None
            merged = any(
                k.tag == _TAG + "merge"
                for m in (root, network)
                if m is not None
                for k, _ in m.value
            )
            try:
                data = loader.construct_document(root)
            except (KeyError, TypeError, IndexError, AttributeError) as e:
                # PyYAML's explicit scalar constructors (e.g. !!bool) can
                # signal malformed data outside its YAMLError hierarchy.
                raise ValueError(EDITOR_ERROR) from e
            return cls(text, data, root, network, leaf, 0, merged)
        finally:
            loader.dispose()

    def value(self) -> tuple[int, Literal["default", "yaml", "invalid"]]:
        if "network" not in self.data:
            return DEFAULT_SECONDS, "default"
        net = self.data["network"]
        if not isinstance(net, dict):
            return 0, "invalid"
        if KEY not in net:
            return DEFAULT_SECONDS, "default"
        value = net[KEY]
        return (value, "yaml") if valid_seconds(value) else (0, "invalid")

    def snapshot(self) -> GraceConfig:
        value, source = self.value()
        revision = None
        # Aliases use source marks of their ANCHOR, not their written site.
        # Leave such documents, multiline values and subtrees to the raw editor.
        leaf = self.leaf
        if (
            not self.merged
            and (
                leaf is None
                or (
                    isinstance(leaf, ScalarNode)
                    and leaf.start_mark.line == leaf.end_mark.line
                )
            )
            and not (
                ("&" in self.text or "*" in self.text)
                and any(
                    isinstance(token, (AliasToken, AnchorToken))
                    for token in yaml.scan(self.text)
                )
            )
        ):
            raw = (
                "absent"
                if leaf is None
                else f"{leaf.tag}\0{self.text[leaf.start_mark.index : leaf.end_mark.index]}"
            )
            revision = hashlib.sha256(raw.encode()).hexdigest()
        return {
            "disconnect_grace_seconds": value,
            "source": source,
            "base_revision": revision,
        }

    def replace(self, value: int) -> str:
        text, leaf = self.text, self.leaf
        newline_match = re.search(r"\r\n|\n|\r", text)
        nl = newline_match[0] if newline_match else "\n"
        if leaf is not None:
            at, end = leaf.start_mark.index, leaf.end_mark.index
            insert = (" " if at == end else "") + str(value)
        else:
            parent = self.network or self.root
            entry = f'"{KEY}": {value}'
            if self.network is None:
                entry = f'"network": {{{entry}}}'
            if parent is None:
                at = self.empty_at
                insert = (nl if at and text[at - 1] not in "\r\n" else "") + entry + nl
            elif parent.flow_style and text[parent.start_mark.index] == "{":
                at = parent.start_mark.index + 1
                insert = entry + (", " if parent.value else "")
            elif not parent.flow_style and parent.value:
                key = parent.value[0][0]
                at, column = key.start_mark.index, key.start_mark.column
                if text[at - column : at] != " " * column:
                    raise ValueError(EDITOR_ERROR)
                insert = entry + nl + " " * column
            else:
                raise ValueError(EDITOR_ERROR)
            end = at
        updated = text[:at] + insert + text[end:]
        expected = dict(self.data)
        expected["network"] = {
            **cast(dict[str, object], self.data.get("network", {})),
            KEY: value,
        }
        # Type-sensitive (False != 0 here; NaNs can be unchanged). Dump only
        # for this invariant, never for persistence; keep comments and CRLF.
        if yaml.safe_dump(load_config_yaml(updated)) != yaml.safe_dump(expected):
            raise ValueError(EDITOR_ERROR)
        return updated


def _read(path: Path) -> tuple[_Document, int]:
    try:
        with path.open(encoding="utf-8", newline="") as handle:
            return _Document.parse(handle.read()), stat.S_IMODE(
                os.fstat(handle.fileno()).st_mode
            )
    except FileNotFoundError:
        return _Document.parse(""), 0o600


def read_grace(path: Path) -> GraceConfig:
    return _read(path)[0].snapshot()


def _version(s: os.stat_result) -> tuple[int, ...]:
    return (s.st_dev, s.st_ino, s.st_mtime_ns, s.st_ctime_ns, s.st_size)


class _FileChanged(Exception):
    pass


@lru_cache(maxsize=4)
def _effective(path: Path, version: tuple[int, ...]) -> int:
    # Never cache data from a different open/rename generation under a previous
    # stat result. Cache only the scalar, not the config document or its secrets.
    with path.open(encoding="utf-8", newline="") as handle:
        if _version(os.fstat(handle.fileno())) != version:
            raise _FileChanged
        text = handle.read()
        if _version(os.fstat(handle.fileno())) != version:
            raise _FileChanged
    try:
        return _Document.parse(text).value()[0]
    except (ValueError, yaml.YAMLError, RecursionError, OverflowError):
        return 0


def effective_grace(path: Path) -> int:
    for _ in range(2):
        try:
            return _effective(path, _version(path.stat()))
        except FileNotFoundError:
            return DEFAULT_SECONDS
        except _FileChanged:
            continue
        except (OSError, ValueError):
            break
    return 0


def _publish(path: Path, updated: str, mode: int) -> None:
    from aistudio_api.infrastructure.utils.common import sync_directory

    if not mode & 0o222 or (path.exists() and not os.access(path, os.W_OK)):
        raise PermissionError("只读配置")
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = None
    try:
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as handle:
            tmp = Path(handle.name)
            handle.write(updated.encode("utf-8"))  # no newline translation
            handle.flush()
            tmp.chmod(mode)
            os.fsync(handle.fileno())
        tmp.replace(path)
    finally:
        if tmp is not None:
            tmp.unlink(missing_ok=True)
    sync_directory(path.parent)


def save_grace(path: Path, value: int, revision: str) -> GraceConfig:
    from aistudio_api.infrastructure.gateway.model_defaults import (
        config_file_write_lock,
        invalidate_config_cache,
    )

    if not valid_seconds(value):
        raise ValueError(RANGE_ERROR)
    with config_file_write_lock():
        path = path.resolve()  # Preserve an operator's symlink; replace its target.
        doc, mode = _read(path)
        current = doc.snapshot()
        if current["base_revision"] is None:
            # A caller with a version can only have read a previously editable
            # structure. Keep their draft, but never target an inherited node.
            raise GraceConflict(EDITOR_ERROR)
        if current["base_revision"] != revision:
            raise GraceConflict(
                "服务器上的断线宽限期已变化，草稿未写入；请先读取最新值"
            )
        if (
            current["source"] != "invalid"
            and current["disconnect_grace_seconds"] == value
        ):
            return current
        updated = doc.replace(value)
        receipt = _Document.parse(updated).snapshot()
        _publish(path, updated, mode)
        invalidate_config_cache()
        return receipt
