"""Local count skips the giant JSON string only for substantial multi-turn text."""

import json
import re
from collections import Counter
from pathlib import PurePath
from types import SimpleNamespace

import httpx
import pytest

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app
from aistudio_api.api.schemas_compat import ClaudeMessagesRequest

_CJK = re.compile("[\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uf900-\ufaff]")


def _stock_dump(value):
    return json.dumps(value, ensure_ascii=False, default=str)


def _stock_response(text):
    counts = Counter(text)
    ascii_chars = sum(n for c, n in counts.items() if c.isascii())
    cjk_chars = sum(n for c, n in counts.items() if _CJK.fullmatch(c))
    other_chars = len(text) - ascii_chars - cjk_chars
    tokens = max(1, int(ascii_chars / 3.5 + cjk_chars + other_chars / 1.5 + 0.5))
    return f'{{"input_tokens":{tokens}}}'.encode()


def _messages(*contents):
    return [
        {"role": "assistant" if i % 2 else "user", "content": content}
        for i, content in enumerate(contents)
    ]


@pytest.fixture
async def client():
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    ) as client:
        yield client


@pytest.fixture
def dump_sizes(monkeypatch):
    sizes = []

    def dumps(value, **options):
        encoded = json.dumps(value, **options)
        sizes.append(len(encoded))
        return encoded

    # Observe only the route, not the HTTP client's or response's JSON encoder.
    monkeypatch.setattr(routes_compat, "json", SimpleNamespace(dumps=dumps))
    return sizes


async def _check(client, fields, projected, dump_sizes, *, split):
    response = await client.post(
        "/v1/messages/count_tokens", json={"model": "local", **fields}
    )
    assert response.status_code == 200, response.text
    assert response.content == _stock_response(_stock_dump(projected))
    parts = (
        [projected["system"], projected["tools"], *projected["messages"]]
        if split
        else [projected]
    )
    assert dump_sizes == [len(_stock_dump(p)) for p in parts]


@pytest.mark.parametrize(
    "suffix",
    ["", "船かな한é", "⚓🌊", '"\\\n\t\x00\x1f\\u0000\\n'],
    ids=["ascii", "bmp", "astral", "escaping"],
)
async def test_large_history_exact_without_whole_dump(client, dump_sizes, suffix):
    # These lengths also differ by several tokens if each part rounds separately.
    turn = "Harbour report. " * 960
    messages = _messages(*([turn] * 23), turn + suffix)
    projected = {"system": None, "tools": None, "messages": messages}
    await _check(client, {"messages": messages}, projected, dump_sizes, split=True)


async def test_media_system_tools_and_ignored_flags_on_split_path(client, dump_sizes):
    data = "QUJD" * 128

    def history(media):
        blocks = [
            {
                "type": "image",
                "source": {"type": "base64", "data": media, "note": "船"},
                "cache_control": {"type": "ephemeral"},
            },
            {"type": "tool_result", "content": "\\n🙂", "is_error": False},
        ]
        return _messages("manifest\t" * 2_800, blocks, "かな🌊\\u0000" * 2_800)

    fixed = {
        "system": [{"type": "text", "text": "Instructions:\n青"}],
        "tools": [
            {
                "name": "t",
                "input_schema": {
                    "type": "object",
                    "properties": {
                        "cargo": {"type": "array", "default": [0, False, None, data]}
                    },
                },
            },
        ],
    }
    wire = {
        **fixed,
        "messages": history(data),
        "stream": True,
        "max_tokens": 80,
        "metadata": {"ignored": data},
    }
    projected = {**fixed, "messages": history(f"<base64 media: {len(data)} chars>")}
    await _check(client, wire, projected, dump_sizes, split=True)


@pytest.mark.parametrize(
    "fields",
    [
        {"messages": []},
        {"messages": _messages("", "ok"), "system": [], "tools": []},
        {"messages": _messages("📓" * 40_000)},
        {"messages": _messages("x" * 40_000, "ok")},
        {"messages": _messages("x" * 8_200, "x" * 8_200)},
        {"messages": _messages("x" * 24_000, "y" * 24_000, *(["hi"] * 128))},
        {
            "messages": _messages(
                [{"type": "text", "text": "a" * 40_000}], [{"text": "b" * 40_000}]
            )
        },
        {
            "messages": _messages("hi", "ok"),
            "system": "instructions",
            "tools": [
                {"input_schema": {"properties": {str(i): {} for i in range(500)}}}
            ],
        },
    ],
    ids=[
        "empty",
        "small",
        "singleton",
        "one-long",
        "low-total",
        "many-tiny",
        "blocks",
        "schema",
    ],
)
async def test_other_shapes_keep_one_dump(client, dump_sizes, fields):
    projected = {"system": None, "tools": None, **fields}
    await _check(client, fields, projected, dump_sizes, split=False)


def _with_extension(value):
    projected = {
        "system": "system",
        "tools": [],
        "messages": _messages("a" * 24_000, "船" * 24_000, [{"extension": value}]),
    }
    req = ClaudeMessagesRequest.model_validate({"model": "local", **projected})
    return req, projected


@pytest.mark.parametrize("case", ["default-str", "bad-key", "circular"])
async def test_nonwire_values_and_late_whole_list_fallback(case):
    # Direct callers may supply objects that a JSON body could never contain.
    cycle = {}
    cycle["again"] = cycle
    value = {
        "default-str": PurePath("港"),
        "bad-key": {(1, 2): None},
        "circular": cycle,
    }[case]
    req, projected = _with_extension(value)
    expected = _stock_dump(projected) if case == "default-str" else str(req.messages)
    response = await routes_compat.claude_count_tokens(req)
    assert response.body == _stock_response(expected)


async def test_unexpected_segment_exception_still_propagates():
    class Broken:
        def __str__(self):
            raise RuntimeError("unexpected rendering failure")

    req, _ = _with_extension(Broken())
    with pytest.raises(RuntimeError, match="unexpected rendering failure"):
        await routes_compat.claude_count_tokens(req)
