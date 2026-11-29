"""Optional proof of original text-Part boundaries for ordinary unary Chat.

The gateway's normal parser is deliberately tolerant and its public projection
can omit fields. Neither is authority to sign a reconstructed display string.
Recognize a small complete wire language; anything else keeps legacy display.
"""

from __future__ import annotations

import base64
import contextlib
import json
import math
import re
from dataclasses import dataclass

from aistudio_api.domain.errors import TransportError
from aistudio_api.domain.models import ModelOutput, ResponsePart
from aistudio_api.domain.tool_signatures import SKIP_THOUGHT_SIGNATURE
from aistudio_api.infrastructure.gateway.wire_parser import (
    WIRE_CHUNK_USAGE_INDEX,
    WIRE_RESPONSE_ID_INDEX,
    _decode_wire_struct,
)
from aistudio_api.infrastructure.gateway.wire_spec import (
    WIRE_FINISH_REASON_STOP,
    PartIndex,
)
from aistudio_api.infrastructure.gateway.wire_types import _encode_wire_args
from aistudio_api.infrastructure.gateway.wire_unicode import validate_json_surrogates

Owners = tuple[tuple[str, str], ...]
_MAX_DOCUMENT_BYTES = 256 * 1024
_MAX_OWNER_BYTES = 64 * 1024
_MAX_OWNERS = 128
_FRAME = re.compile(r"[ \t\r\n]*(?:\)\]\}'[ \t\r\n]*)?")
_JSON_SPACE = re.compile(r"[ \t\r\n]*")
_MARKER = PartIndex.THOUGHT_SIGNATURE
_FLAGS = (PartIndex.THOUGHT_LEAD, PartIndex.THOUGHT_FLAG, PartIndex.THOUGHT_ALT_FLAG)
_CALLS = (PartIndex.FUNCTION_CALL, PartIndex.FUNCTION_CALL_ALT)
_METER_SLOTS = frozenset({0, 1, 2, 3, 9})


def _finite_number(token: str) -> float:
    number = float(token)
    if not math.isfinite(number):
        raise ValueError("Non-finite number")
    return number


def _unique_keys(pairs: list[tuple[str, object]]) -> dict[str, object]:
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("Duplicate key")
    return result


_DECODER = json.JSONDecoder(
    parse_constant=_finite_number,
    parse_float=_finite_number,
    object_pairs_hook=_unique_keys,
)


def _opaque(marker: str) -> bool:
    if not marker or len(marker) > _MAX_OWNER_BYTES or marker == SKIP_THOUGHT_SIGNATURE:
        return False
    data = base64.b64decode(marker, validate=True)
    if not data or base64.b64encode(data).decode("ascii") != marker:
        return False
    # The existing inbound reader unwraps self-identifying JSON, including
    # encoded UTF-16/32. Do not publish anything it might reinterpret.
    try:
        envelope = json.loads(data)
    except (UnicodeError, json.JSONDecodeError):
        return True
    return not (isinstance(envelope, dict) and "aistudio_thought_signature" in envelope)


def _ordinary_usage(value: object) -> bool:
    # Only the documented scalar counters; a nested candidate or unfamiliar
    # metadata must not stand in for a row we did not inspect.
    return (
        isinstance(value, list)
        and len(value) <= 10
        and all(
            n is None or (i in _METER_SLOTS and type(n) is int and n >= 0)
            for i, n in enumerate(value)
        )
    )


def _candidate(row: object) -> tuple[list, bool] | None:
    """One documented row, one model candidate. Never search for nested rows."""
    if not isinstance(row, list) or not row or len(row) > WIRE_RESPONSE_ID_INDEX + 1:
        return None
    for slot, value in enumerate(row):
        if slot == 0 or value is None:
            continue
        if not (
            (slot == WIRE_CHUNK_USAGE_INDEX and _ordinary_usage(value))
            or (slot == WIRE_RESPONSE_ID_INDEX and isinstance(value, str))
        ):
            return None
    container = row[0]
    if not isinstance(container, list) or len(container) != 1:
        return None
    candidate = container[0]
    if not isinstance(candidate, list) or not 1 <= len(candidate) <= 5:
        return None
    content, reason, other, message, ratings = (candidate + [None] * 4)[:5]
    stop = type(reason) is int and reason == WIRE_FINISH_REASON_STOP
    if (
        (reason is not None and not stop)
        or other is not None
        or (message not in (None, "") and not (stop and message == "STOP"))
        or ratings not in (None, [])
    ):
        return None
    if content is None and stop:
        return [], True
    if not (
        isinstance(content, list)
        and len(content) == 2
        and isinstance(content[0], list)
        and content[1] == "model"
    ):
        return None
    return content[0], stop


def _signed_text(part: list, fields: set[int]) -> tuple[str, str] | None:
    for flag in _FLAGS:
        if fields != {PartIndex.TEXT, _MARKER, flag}:
            continue
        text, marker, value = part[PartIndex.TEXT], part[_MARKER], part[flag]
        active = (
            type(value) is int and value == 1
            if flag == PartIndex.THOUGHT_ALT_FLAG
            else value is True
        )
        if active and isinstance(text, str) and isinstance(marker, str):
            return text, marker
    return None


def _complete_call_id(part: list, fields: set[int]) -> str | None:
    # No argument shards, anonymous calls or ID merging. Only complete named
    # calls, with a JSON object or the serializer's canonical positional struct.
    payload = fields - {_MARKER}
    if len(payload) != 1 or (slot := next(iter(payload))) not in _CALLS:
        return None
    call = part[slot]
    if not isinstance(call, list) or len(call) != 3:
        return None
    name, args, call_id = call
    if not all(isinstance(s, str) and s.strip() for s in (name, call_id)):
        return None
    if isinstance(args, list):
        # JSON distinguishes booleans from integers (Python equality doesn't).
        rebuilt = _encode_wire_args(_decode_wire_struct(args))
        if json.dumps(rebuilt) != json.dumps(args):
            return None
    elif not isinstance(args, dict):
        return None
    if _MARKER in fields and not (
        isinstance(part[_MARKER], str) and _opaque(part[_MARKER])
    ):
        return None
    return call_id


def _read_owners(raw: str) -> Owners:
    # Cap before slicing, encoding, or JSON decoding. Non-ASCII text is
    # conservatively costed at four UTF-8 bytes per character.
    if (
        type(raw) is not str
        or not raw
        or len(raw) > _MAX_DOCUMENT_BYTES
        or (not raw.isascii() and len(raw) > _MAX_DOCUMENT_BYTES // 4)
    ):
        return ()
    frame = _FRAME.match(raw)
    assert frame is not None
    validate_json_surrogates(raw)
    doc, end = _DECODER.raw_decode(raw, frame.end())
    if not _JSON_SPACE.fullmatch(raw, end) or not isinstance(doc, list) or not doc:
        return ()
    # Only direct row, [row, ...] or [[row, ...]]. Consume every member.
    if _candidate(doc) is not None:
        rows = [doc]
    elif len(doc) == 1 and isinstance(doc[0], list) and _candidate(doc[0]) is None:
        rows = doc[0]
    else:
        rows = doc

    owners: list[tuple[str, str]] = []
    size = 0
    body = stopped = False
    call_ids: set[str] = set()
    for row in rows:
        current = _candidate(row)
        if stopped or current is None:
            return ()
        parts, stopped = current
        for part in parts:
            if not isinstance(part, list) or not 1 <= len(part) <= _MARKER + 1:
                return ()
            fields = {i for i, value in enumerate(part) if value is not None}
            if owner := _signed_text(part, fields):
                text, marker = owner
                if (
                    body
                    or len(owners) >= _MAX_OWNERS
                    or size + len(text) + len(marker) > _MAX_OWNER_BYTES
                ):
                    return ()
                size += (
                    len(text) if text.isascii() else len(text.encode("utf-8"))
                ) + len(marker)
                if size > _MAX_OWNER_BYTES or not _opaque(marker):
                    return ()
                owners.append(owner)
                continue
            body = True
            if (
                fields == {PartIndex.TEXT}
                and isinstance(text := part[PartIndex.TEXT], str)
                and text
                and not call_ids
            ):
                continue
            call_id = _complete_call_id(part, fields)
            if not call_id or call_id in call_ids:
                return ()
            call_ids.add(call_id)
    return tuple(owners) if stopped and len(owners) >= 2 else ()


@dataclass(slots=True, repr=False)
class UnaryChatPrefix:
    """Route-local, never attached to a Gemini response, trace, or cache."""

    owners: Owners = ()

    def inspect(self, output: ModelOutput) -> None:
        # Avoid the second parse on the common path. A legacy/synthetic output
        # without ordered Parts is never proof, even when accompanied by text.
        self.owners = ()
        if len(output.candidates) != 1:
            return
        candidate = output.candidates[0]
        ordered = candidate.ordered_parts
        if (
            candidate.tool_interrupted
            or candidate.finish_reason != WIRE_FINISH_REASON_STOP
            or not ordered
            or len(ordered) < 2
            or not all(
                isinstance(p, ResponsePart)
                and p.thought
                and p.text_present
                and p.thought_signature
                for p in ordered[:2]
            )
        ):
            return
        # Invalid optional evidence must never change or retry a completion.
        with contextlib.suppress(ValueError, TransportError, RecursionError):
            self.owners = _read_owners(output.raw_response)
