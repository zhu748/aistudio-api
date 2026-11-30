"""Read client captures whose final field is a streamed JSON string."""

from __future__ import annotations

import codecs
import json
import re
from collections.abc import Iterator
from typing import BinaryIO

_HEADER_LIMIT = 512 * 1024
_MAX_HEADER_BYTES = 4 * 1024 * 1024
_BODY_PREVIEW_BYTES = 32 * 1024
_DECODER = json.JSONDecoder()
_SPACE = re.compile(r"[ \r\n\t]*")


def _before_field(text: str, start: int, field: str) -> tuple[dict[str, object], int]:
    """Decode complete fields before the given member of a JSON object."""
    values: dict[str, object] = {}
    if text[start : start + 1] != "{":
        raise ValueError("capture metadata is not an object")
    pos = start + 1
    while True:
        pos = _skip_space(text, pos)
        key, end = _DECODER.raw_decode(text, pos)
        colon = _skip_space(text, end)
        if not isinstance(key, str) or text[colon : colon + 1] != ":":
            raise ValueError("invalid capture field")
        pos = _skip_space(text, colon + 1)
        if key == field:
            return values, pos
        values[key], end = _DECODER.raw_decode(text, pos)
        comma = _skip_space(text, end)
        if text[comma : comma + 1] != ",":
            raise ValueError("missing capture field")
        pos = comma + 1


def _skip_space(text: str, pos: int) -> int:
    match = _SPACE.match(text, pos)
    return match.end() if match is not None else pos


def _split_client_header(head: str) -> tuple[dict[str, object], int] | None:
    metadata, client_start = _before_field(head, 0, "client_request")
    client, quote = _before_field(head, client_start, "body")
    if client.get("source") != "client" or client.get("body_encoding") not in (
        "utf-8",
        "base64",
    ):
        return None
    if quote == len(head):
        raise ValueError("capture body starts beyond prefix")
    if head[quote] != '"':
        return None
    metadata["client_request"] = client
    return metadata, len(head[: quote + 1].encode())


def split_client_dump(
    source: BinaryIO, *, extended: bool = False
) -> tuple[dict[str, object], int] | None:
    """Locate the final body without loading it.

    Even an oversized current dump is unavailable if the body's opening
    quote falls outside the first 4 MiB.
    """
    try:
        source.seek(-3, 2)
        if source.read(3) != b'"}}':
            return None
        source.seek(0)
        decoder = codecs.getincrementaldecoder("utf-8")()
        budget = _HEADER_LIMIT
        head = decoder.decode(source.read(budget))
        while True:
            try:
                return _split_client_header(head)
            except ValueError:
                # The writer's compact object may have both a parsed response
                # and its raw text before client_request. Grow only when the
                # legacy fallback is unavailable and the framing still fits.
                if (
                    not extended
                    or budget >= _MAX_HEADER_BYTES
                    or not head.startswith('{"')
                ):
                    return None
            extra = source.read(min(budget, _MAX_HEADER_BYTES - budget))
            if not extra:
                return None
            head += decoder.decode(extra)
            budget += len(extra)
    except (ValueError, OSError, RecursionError):
        return None


def _string_end(data: bytes, escaped: bool = False) -> tuple[int, bool]:
    """Find the next unescaped quote, carrying escape parity across reads."""
    pos = int(escaped)
    while (quote := data.find(b'"', pos)) != -1:
        start = quote
        while start > pos and data[start - 1] == 92:
            start -= 1
        if (quote - start) % 2 == 0:
            return quote, False
        pos = quote + 1
    end = len(data)
    start = end
    while start > pos and data[start - 1] == 92:
        start -= 1
    return -1, (end - start) % 2 != 0


def preview_client_body(source: BinaryIO, offset: int) -> tuple[str | None, bool]:
    source.seek(offset)
    sample = source.read(_BODY_PREVIEW_BYTES + 1)
    end, _ = _string_end(sample)
    if 0 <= end <= _BODY_PREVIEW_BYTES:
        return json.loads(b'"' + sample[:end] + b'"'), False
    sample = sample[:_BODY_PREVIEW_BYTES]
    # The last bytes may end in an escape or a UTF-8 character.
    for trim in range(13):
        try:
            return json.loads(b'"' + sample[: len(sample) - trim] + b'"'), True
        except (ValueError, UnicodeDecodeError):
            continue
    return None, True


def client_body_chunks(source: BinaryIO, offset: int) -> Iterator[bytes]:
    """Yield only the body string content, excluding any following fields."""
    source.seek(offset)
    escaped = False
    while chunk := source.read(64 * 1024):
        end, escaped = _string_end(chunk, escaped)
        if end >= 0:
            if end:
                yield chunk[:end]
            return
        yield chunk
    raise ValueError("client capture body is incomplete")
