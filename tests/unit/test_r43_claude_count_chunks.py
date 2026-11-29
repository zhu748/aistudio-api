"""Long local Claude estimates keep exact weights with bounded regex input."""

import json
from collections import Counter

import httpx
import pytest

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app

_LIMIT = 32_768
_CJK_RANGES = (
    (0x3040, 0x30FF),
    (0x3400, 0x4DBF),
    (0x4E00, 0x9FFF),
    (0xAC00, 0xD7AF),
    (0xF900, 0xFAFF),
)


def _expected(text: str) -> int:
    # Exact integer units of 1/21 token: ASCII = 6, CJK = 21, other = 14.
    units = 0
    for ch, count in Counter(text).items():
        cp = ord(ch)
        if cp < 128:
            units += 6 * count
        elif any(lo <= cp <= hi for lo, hi in _CJK_RANGES):
            units += 21 * count
        else:
            units += 14 * count
    return (units + 10) // 21


@pytest.mark.parametrize("size", [_LIMIT - 1, _LIMIT, _LIMIT + 1, 2 * _LIMIT + 1])
def test_exact_unicode_classes_at_chunk_edges(size):
    edges = "".join(
        chr(cp) for lo, hi in _CJK_RANGES for cp in (lo - 1, lo, hi, hi + 1)
    )
    sample = "\x00\x7f\x80e\u0301\ud800\U00020000🙂" + edges
    text = (sample * (size // len(sample) + 1))[:size]
    assert routes_compat._estimate_tokens(text) == _expected(text)


def test_fractional_counts_are_rounded_only_once():
    # Each block has 2/7 of a token beyond its integer part; three add up to one.
    block = "漢" * (_LIMIT - 1) + "a"
    text = block * 3
    assert _expected(text) == 3 * _expected(block) + 1
    assert routes_compat._estimate_tokens(text) == _expected(text)


async def test_public_count_bounds_mixed_regex_work_and_skips_pure_ascii(monkeypatch):
    lengths: list[int] = []
    pattern = routes_compat._CJK_RUN_RE

    class RecordSub:
        def sub(self, replacement: str, text: str) -> str:
            lengths.append(len(text))
            return pattern.sub(replacement, text)

    monkeypatch.setattr(routes_compat, "_CJK_RUN_RE", RecordSub())
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    ) as client:
        for text in (
            "ferry. " * 16_000,
            "说明 fn_city 可在 UTF-8 下使用🙂。\n" * 16_000,
        ):
            projected = {
                "system": None,
                "tools": None,
                "messages": [{"role": "user", "content": text}],
            }
            response = await client.post(
                "/v1/messages/count_tokens", json={"model": "local", **projected}
            )
            assert response.status_code == 200
            expected = _expected(json.dumps(projected, ensure_ascii=False))
            assert response.json() == {"input_tokens": expected}
            if text.isascii():
                assert not lengths
            else:
                assert len(lengths) > 1
                assert max(lengths) <= _LIMIT
