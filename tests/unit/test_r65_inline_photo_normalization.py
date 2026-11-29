"""Large compact SDK photos avoid the general normalizer without changing wire bytes."""

from __future__ import annotations

import base64
from typing import SupportsIndex

import pytest
from google.genai import types
from test_compat_media_routes import _serialized_contents
from test_r17_native_tool_media import _sdk
from test_r46_native_terminal_delivery import _swatch
from test_signed_part_roundtrip import MODEL, route as route

from aistudio_api.domain.tool_signatures import SKIP_THOUGHT_SIGNATURE
from aistudio_api.infrastructure.gateway import wire_types
from aistudio_api.infrastructure.gateway.wire_spec import PartIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_MIN = 32_768


@pytest.fixture
def general_calls(monkeypatch):
    general = wire_types._normalize_standard_base64
    calls = []

    def observe(value, *, pad_standard=False):
        calls.append((len(value), pad_standard))
        return general(value, pad_standard=pad_standard)

    monkeypatch.setattr(wire_types, "_normalize_standard_base64", observe)
    return calls


async def test_stock_sdk_photo_reaches_native_wire_without_general_copy(
    route, general_calls
):
    png = _swatch(51)
    standard = base64.b64encode(png).decode("ascii")
    assert "+" in standard and "/" in standard and len(standard) >= _MIN
    sent = _serialized_contents(route)
    route.wire.reply(AistudioPart(text="Blue."))
    async with _sdk(route) as sdk:
        reply = await sdk.models.generate_content(
            model=MODEL,
            contents=types.Content(
                role="user",
                parts=[
                    types.Part(text="Which color?"),
                    types.Part.from_bytes(data=png, mime_type="image/png"),
                ],
            ),
        )
    assert reply.text == "Blue."
    assert sent == [
        [[[[None, "Which color?"], [None, None, ["image/png", standard]]], "user"]]
    ]
    assert general_calls == []


@pytest.mark.parametrize(
    ("length", "tail", "expected", "compact"),
    [
        (_MIN - 4, "-_8=", "+/8=", False),
        (_MIN, "-A+/", "+A+/", True),
        (_MIN, "_x==", "/x==", True),  # Parent accepts nonzero discarded bits.
        (_MIN + 4, "-_8=", "+/8=", True),
        (_MIN + 3, "-_8", "+/8=", False),
        (_MIN + 1, "-", None, False),  # Would require three '='.
        (_MIN, "+A/=", "+A/=", False),
        (_MIN, "-=A=", None, False),
        (_MIN, "-===", None, False),
        (_MIN, "-A=A", None, False),
        (_MIN, "_A\0=", None, False),
        (_MIN, "-A!/", None, False),
        (_MIN, "-Aé/", None, False),
    ],
)
def test_compact_boundaries_and_parent_wire(
    length, tail, expected, compact, general_calls
):
    prefix = "aB+/" * ((length - len(tail)) // 4)
    raw = prefix + tail
    assert len(raw) == length
    assert AistudioPart(inline_data=("image/png", raw)).to_wire() == [
        None,
        None,
        ["image/png", raw if expected is None else prefix + expected],
    ]
    assert general_calls == ([] if compact else [(length, False)])


def test_wrapping_and_short_cleaned_values_stay_on_original_path(
    monkeypatch, general_calls
):
    class CompactOnlyTable:
        def __getitem__(self, _code):
            raise AssertionError(
                "wrapped data should not allocate a rejected translation"
            )

    monkeypatch.setattr(wire_types, "_INLINE_B64_TABLE", CompactOnlyTable())
    prefix = "AA+/" * (_MIN // 4)
    for ws in (
        " ",
        "\t",
        "\n",
        "\v",
        "\f",
        "\r",
        "\x1c",
        "\x1d",
        "\x1e",
        "\x1f",
        "\u00a0",
        "\u2003",
    ):
        # Both raw spellings align; only the second needs padding after split.
        for raw in (prefix + ws * 4 + "-_8=", prefix + ws + "-_8"):
            assert wire_types._normalize_inline_base64(raw) == prefix + "+/8="
            assert general_calls.pop() == (len(raw), False)
    raw = " " * (_MIN - 4) + "-_8="
    assert wire_types._normalize_inline_base64(raw) is raw
    assert general_calls == [(len(raw), False)]


def test_string_subclass_is_not_inspected_before_parent_operations():
    seen = []

    class Spelling(str):
        def __len__(self):
            seen.append("len")
            return super().__len__()

        def split(
            self, sep: str | None = None, maxsplit: SupportsIndex = -1
        ) -> list[str]:
            seen.append("split")
            return super().split(sep, maxsplit)

        def isascii(self):
            raise AssertionError("unexpected fast-path inspection")

    raw = Spelling("-_+/" * (_MIN // 4))
    assert wire_types._normalize_inline_base64(raw) == "+/+/" * (_MIN // 4)
    assert seen == ["len", "split"]


@pytest.mark.parametrize("skip", [False, True])
def test_only_inline_slot_uses_compact_path_with_an_independent_signature(
    skip, general_calls
):
    encoded = "-_+/" * (_MIN // 4)
    standard = "+/+/" * (_MIN // 4)
    signature = SKIP_THOUGHT_SIGNATURE if skip else encoded
    wire = AistudioPart(
        inline_data=("image/png", encoded),
        inline_filename="blue.png",
        text="Swatch.",
        thought_signature=signature,
    ).to_wire()
    assert wire[PartIndex.TEXT] == "Swatch."
    assert wire[PartIndex.INLINE_DATA] == [
        "image/png",
        standard,
        None,
        None,
        None,
        "blue.png",
    ]
    assert wire[PartIndex.THOUGHT_SIGNATURE] == (signature if skip else standard)
    assert general_calls == ([] if skip else [(_MIN, True)])
