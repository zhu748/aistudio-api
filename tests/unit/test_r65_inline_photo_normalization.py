"""Large compact SDK photos avoid the general normalizer without changing wire bytes."""

from __future__ import annotations

import base64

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


@pytest.fixture
def compact_codes(monkeypatch):
    table = wire_types._INLINE_B64_TABLE
    codes = set()

    class ObservedTable:
        def __getitem__(self, code: int) -> int:
            codes.add(code)
            return table[code]

    monkeypatch.setattr(wire_types, "_INLINE_B64_TABLE", ObservedTable())
    return codes


async def test_stock_sdk_photo_reaches_native_wire_without_general_copy(
    route, general_calls, compact_codes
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
    assert {ord("-"), ord("_")} <= compact_codes


@pytest.mark.parametrize(
    ("length", "tail", "expected", "compact"),
    [
        (_MIN - 4, "-_8=", "+/8=", False),
        (_MIN, "-A+/", None, False),  # Do not repair mixed alphabets.
        (_MIN, "_x==", None, True),  # Nonzero discarded bits are malformed.
        (_MIN, "_w==", "/w==", True),
        (_MIN + 4, "-_8=", "+/8=", True),
        (_MIN + 3, "-_8", "+/8=", False),
        (_MIN + 1, "-", None, False),  # Would require three '='.
        (_MIN, "+A/=", "+A/=", False),
        (_MIN, "-=A=", None, True),
        (_MIN, "-===", None, True),
        (_MIN, "-A=A", None, True),
        (_MIN, "_A\0=", None, True),
        (_MIN, "-A!B", None, True),
        (_MIN, "-AéB", None, False),
    ],
)
def test_compact_boundaries_and_canonical_wire(
    length, tail, expected, compact, compact_codes
):
    prefix = "aB01" * ((length - len(tail)) // 4)
    raw = prefix + tail
    assert len(raw) == length
    assert AistudioPart(inline_data=("image/png", raw)).to_wire() == [
        None,
        None,
        ["image/png", raw if expected is None else prefix + expected],
    ]
    assert bool(compact_codes) is compact


def test_wrapping_and_short_cleaned_values_use_general_media_rules(compact_codes):
    prefix = "AAbc" * (_MIN // 4)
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
    raw = " " * (_MIN - 4) + "-_8="
    assert wire_types._normalize_inline_base64(raw) == "+/8="
    assert not compact_codes


def test_string_subclass_is_not_inspected_by_compact_path(compact_codes):
    class Spelling(str):
        def isascii(self):
            raise AssertionError("unexpected fast-path inspection")

    raw = Spelling("-_AB" * (_MIN // 4))
    assert wire_types._normalize_inline_base64(raw) == "+/AB" * (_MIN // 4)
    assert not compact_codes


@pytest.mark.parametrize("skip", [False, True])
@pytest.mark.parametrize("mixed", [False, True])
def test_only_inline_slot_uses_compact_path_with_an_independent_signature(
    skip, mixed, general_calls, compact_codes
):
    # A signature historically accepts a mixed spelling, even when a media
    # value in the very same part must preserve it as malformed.
    encoded = ("-_+/" if mixed else "-_AB") * (_MIN // 4)
    standard = ("+/+/" if mixed else "+/AB") * (_MIN // 4)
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
        encoded if mixed else standard,
        None,
        None,
        None,
        "blue.png",
    ]
    assert wire[PartIndex.THOUGHT_SIGNATURE] == (signature if skip else standard)
    assert general_calls == ([] if skip else [(_MIN, True)])
    assert bool(compact_codes) is not mixed
