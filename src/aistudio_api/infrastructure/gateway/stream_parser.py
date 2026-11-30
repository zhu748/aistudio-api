"""Incremental parser for AI Studio streaming responses with truncated JSON repair."""

from __future__ import annotations

import json
import re
from collections.abc import Callable, Generator

from aistudio_api.infrastructure.gateway.wire_parser import (
    WIRE_RESPONSE_ID_INDEX,
    parse_chunk_usage,
    parse_response_chunk,
)
from aistudio_api.infrastructure.gateway.wire_unicode import (
    INCOMPLETE_SURROGATE_PAIR,
    is_json_escape,
    validate_json_surrogates,
)

XSSI_PREFIX = ")]}'"
_MAX_JSON_CHUNK_BYTES = 64 * 1024 * 1024
_MAX_REPAIR_CHARS = 1024 * 1024
_FRAGMENTS_PER_BLOCK = 128
_DIRECT_FRAGMENT_CHARS = 1024

_STRUCT_SCAN_RE = re.compile(r'["\[\]{}]')
_REPAIR_SCAN_RE = re.compile(r'["\\\[\]{}\x00-\x1f]')

_TRAILING_JUNK = " \t\r\n,"
_INCOMPLETE_UNICODE_RE = re.compile(r"\\u[0-9a-fA-F]{0,3}$")

_CONTROL_ESCAPES = {
    "\n": "\\n",
    "\r": "\\r",
    "\t": "\\t",
    "\b": "\\b",
    "\f": "\\f",
}


def _escape_control_char(ch: str) -> str:
    """把字符串里的裸控制符转成合法 JSON 转义（截断流里常见）。"""
    return _CONTROL_ESCAPES.get(ch) or f"\\u{ord(ch):04x}"


def _trim_unicode_suffix(text: str, suffix: re.Pattern[str]) -> str:
    """Trim an unfinished Unicode escape/pair, but not literal backslash text."""
    # The longest possible suffix is a six-character escape plus five of the next.
    match = suffix.search(text, max(0, len(text) - 11))
    if not match:
        return text
    if not is_json_escape(text, match.start()):
        return text
    return text[: match.start()]


def _close_json_fragment(fragment: str) -> str | None:
    """补全一个截断的 JSON 片段：闭合字符串 / 数组 / 对象、处理末尾反斜杠。"""
    if not isinstance(fragment, str) or not fragment.strip():
        return None

    closers: list[str] = []
    out: list[str] = []
    in_string = False
    escaped_at = -2
    start = 0
    # Preserve spans of ordinary text. A list of individual characters can
    # consume dozens of bytes per character on a large non-ASCII fragment.
    for match in _REPAIR_SCAN_RE.finditer(fragment):
        index = match.start()
        ch = match[0]
        if in_string:
            if index == escaped_at + 1:
                continue
            if ch == "\\":
                escaped_at = index
            elif ch == '"':
                in_string = False
            elif ch < " ":
                out.append(fragment[start:index])
                out.append(_escape_control_char(ch))
                start = index + 1
            continue

        if ch == '"':
            in_string = True
        elif ch == "[":
            closers.append("]")
        elif ch == "{":
            closers.append("}")
        elif closers and closers[-1] == ch:
            closers.pop()

    end = len(fragment) - int(in_string and escaped_at == len(fragment) - 1)
    text = fragment[start:end]
    if out:
        out.append(text)
        text = "".join(out)
    if in_string:
        text = _trim_unicode_suffix(text, _INCOMPLETE_UNICODE_RE)
        text += '"'
    text = text.rstrip(_TRAILING_JUNK)
    text += "".join(reversed(closers))
    return text


def _cut_at_last_top_level_comma(fragment: str) -> str:
    """丢掉最深未闭合容器的半个元素，保留已收到的兄弟元素。"""
    in_string = False
    escape = False
    commas: list[int] = []
    for index, ch in enumerate(fragment):
        if in_string:
            if escape:
                escape = False
            elif ch == "\\":
                escape = True
            elif ch == '"':
                in_string = False
            continue
        if ch == '"':
            in_string = True
        elif ch in "[{":
            commas.append(-1)
        elif ch in "]}":
            if commas:
                commas.pop()
        elif ch == "," and commas:
            commas[-1] = index
    for comma in reversed(commas):
        if comma > 0:
            return fragment[:comma]
    return ""


def _repair_truncated_json(fragment: str) -> object | None:
    """把截断的 JSON 片段补全成可解析对象；救不回来返回 None。"""
    if len(fragment) > _MAX_REPAIR_CHARS or not fragment.strip():
        return None

    candidate = fragment
    for _ in range(8):
        repaired = _close_json_fragment(candidate)
        if repaired is not None:
            try:
                return json.loads(repaired)
            except (TypeError, ValueError):
                pass
        candidate = _cut_at_last_top_level_comma(candidate)
        if not candidate:
            break
    return None


class JSONChunkSizeExceeded(ValueError):
    pass


def _odd_backslash_run(text: str, end: int, start: int) -> bool:
    index = end
    while index > start and text[index - 1] == "\\":
        index -= 1
    return (end - index) % 2 != 0


class IncrementalJSONStreamParser:
    """增量流式 JSON 数组提取器。

    Google AI Studio 流式响应的外层结构为 XSSI 前缀后跟随二维/三维数组：
    `)]}'\\n[[ [candidate, finish_reason], null, usage, ..., response_id ]]`
    顶层包裹数组为深度 1，中间批次数组为深度 2，内部独立的每个分块为深度 3。
    因此本状态机在深度到达 3 时标记分块起始，退回深度 2 时切出完整 chunk 并反序列化。
    """

    def __init__(
        self,
        *,
        max_chunk_bytes: int | None = None,
        reserve_bytes: Callable[[int], None] | None = None,
    ) -> None:
        # Coalesce tiny network fragments in batches. A byte limit alone
        # cannot bound the overhead of millions of individual str objects.
        self._fragments: list[str] = []
        self._blocks: list[str] = []
        self._chunk_size = 0
        self._max_chunk_bytes = max_chunk_bytes or _MAX_JSON_CHUNK_BYTES
        self._reserve_bytes = reserve_bytes
        self._preamble = ""
        self.depth: int = 0
        self._containers: list[str] = []
        self.in_string: bool = False
        self.escape: bool = False
        self.chunk_start: int | None = None
        self.preamble_skipped: bool = False

    @property
    def buffer(self) -> str:
        return self._preamble + self._join_fragments()

    def _join_fragments(self) -> str:
        if not self._blocks:
            return "".join(self._fragments)
        if not self._fragments:
            return "".join(self._blocks)
        return "".join((*self._blocks, *self._fragments))

    def _flush_fragments(self) -> None:
        if self._fragments:
            self._blocks.append("".join(self._fragments))
            self._fragments.clear()

    def _append(self, fragment: str) -> None:
        self._chunk_size += (
            len(fragment) if fragment.isascii() else len(fragment.encode("utf-8"))
        )
        if self._chunk_size > self._max_chunk_bytes:
            raise JSONChunkSizeExceeded("Upstream JSON chunk exceeds size limit")
        if self._reserve_bytes is not None:
            self._reserve_bytes(self._chunk_size)
        if len(fragment) >= _DIRECT_FRAGMENT_CHARS:
            self._flush_fragments()
            self._blocks.append(fragment)
        else:
            self._fragments.append(fragment)
            if len(self._fragments) == _FRAGMENTS_PER_BLOCK:
                self._flush_fragments()

    def feed(self, data: str) -> Generator[list[object], None, None]:
        if not self.preamble_skipped:
            data = (self._preamble + data).lstrip()
            self._preamble = ""
            if not data or (
                len(data) < len(XSSI_PREFIX) and XSSI_PREFIX.startswith(data)
            ):
                self._preamble = data
                return
            if data.startswith(XSSI_PREFIX):
                data = data[len(XSSI_PREFIX) :]
            self.preamble_skipped = True

        pos, size = 0, len(data)
        start = 0 if self.chunk_start is not None else None
        if size and self.escape:
            self.escape = False
            pos = 1
        while pos < size:
            if self.in_string:
                # Only escapes immediately before a quote or fragment boundary
                # affect framing. json.loads validates the other escapes later.
                quote = data.find('"', pos)
                if quote < 0:
                    self.escape = _odd_backslash_run(data, size, pos)
                    break
                if not _odd_backslash_run(data, quote, pos):
                    self.in_string = False
                pos = quote + 1
                continue
            match = _STRUCT_SCAN_RE.search(data, pos)
            if match is None:
                break
            index = match.start()
            ch = data[index]
            pos = index + 1
            if ch in "[{":
                self._containers.append(ch)
                if len(self._containers) > 128:
                    raise ValueError("Upstream JSON nesting exceeds 128 levels")
            elif ch in "]}":
                expected = "[" if ch == "]" else "{"
                if not self._containers or self._containers.pop() != expected:
                    raise ValueError("Unbalanced upstream JSON container")
            if ch == '"':
                self.in_string = True
            elif ch == "[":
                self.depth += 1
                if self.depth == 3:
                    self.chunk_start = 0
                    start = index
            elif ch == "]":
                self.depth -= 1
                if self.depth < 0:
                    raise ValueError("Unbalanced upstream JSON array")
                if self.depth == 2 and start is not None:
                    self._append(data[start:pos])
                    chunk = self._join_fragments()
                    self._fragments.clear()
                    self._blocks.clear()
                    self._chunk_size = 0
                    self.chunk_start = None
                    start = None
                    validate_json_surrogates(chunk)
                    # A structurally closed chunk is normally valid JSON, but
                    # a middlebox may inject bare control chars inside strings
                    # (still balanced). _close_json_fragment has the escaping
                    # capability, so fall back to repair before giving up;
                    # only finish() may repair an actual EOF-truncated fragment.
                    try:
                        parsed = json.loads(chunk)
                    except ValueError:
                        repaired = _repair_truncated_json(chunk)
                        if not isinstance(repaired, list):
                            raise
                        parsed = repaired
                        del repaired
                    del chunk  # Do not retain the joined wire row across the yield.
                    if isinstance(parsed, list):
                        yield parsed
                    del parsed
        if start is not None:
            self._append(data[start:])

    def finish(self) -> Generator[list[object], None, None]:
        """流结束：把缓冲区里最后一个不完整的分块修复后交出去，防止丢字/丢finish/丢usage。"""
        suffix = ""
        if self.in_string and self._containers[:3] == ["[", "[", "["]:
            # The first two arrays wrap the chunk and are not buffered. Only
            # keep its unfinished string and the bounded stack of inner closers.
            suffix = '"' + "".join(
                "]" if opener == "[" else "}"
                for opener in reversed(self._containers[2:])
            )
        fragment = ""
        if self.chunk_start is not None:
            fragment = self.buffer[self.chunk_start :]
            if self.in_string:
                # Check the physical EOF, before generic repair can trim another
                # escape or close the string on a lone high surrogate.
                fragment = _trim_unicode_suffix(fragment, INCOMPLETE_SURROGATE_PAIR)
        self._fragments.clear()
        self._blocks.clear()
        self._chunk_size = 0
        self._preamble = ""
        self.chunk_start = None
        self.depth = 0
        self._containers.clear()
        self.in_string = False
        self.escape = False

        if not fragment.strip():
            return
        # Generic repair can discard partial elements; check the actual wire
        # after trimming only an ambiguous pair prefix at the physical EOF.
        validate_json_surrogates(fragment)
        # For an ordinary open string, let the JSON decoder consume the joined
        # fragment instead of rebuilding long text one character at a time.
        try:
            repaired = json.loads(fragment + suffix) if suffix else None
        except ValueError:
            repaired = None
        if repaired is None:
            repaired = _repair_truncated_json(fragment)
        del fragment
        if not isinstance(repaired, list):
            return
        if parse_chunk_usage(repaired):
            yield repaired
            return
        if (
            len(repaired) > WIRE_RESPONSE_ID_INDEX
            and isinstance(repaired[WIRE_RESPONSE_ID_INDEX], str)
            and repaired[WIRE_RESPONSE_ID_INDEX]
        ):
            yield repaired
            return
        container = repaired[0] if repaired else None
        if isinstance(container, list) and container:
            candidate = parse_response_chunk(repaired)
            if (
                candidate.has_content
                or candidate.thinking
                or candidate.reasoning_images
                or candidate.thought_signature
                or candidate.finish_reason is not None
                or candidate.finish_message
                or candidate.safety_ratings
            ):
                yield repaired


__all__ = [
    "XSSI_PREFIX",
    "IncrementalJSONStreamParser",
]
