"""Stop matching keeps exact text across overlapping and Unicode fragments."""

from __future__ import annotations

import random
from itertools import pairwise

import pytest

from aistudio_api.application.stream_utils import StopSequenceBuffer


def _reference(text: str, sequences: list[str]) -> tuple[str, str | None]:
    # Read one code point at a time, independent of the tested chunk layout.
    for end in range(1, len(text) + 1):
        completed = (s for s in sequences if s and text.endswith(s, 0, end))
        if hit := max(completed, key=len, default=""):
            return text[: end - len(hit)], hit
    return text, None


@pytest.mark.parametrize(
    ("text", "sequences", "expected"),
    [
        ("p[[END]]", ["[[END]]", "END"], ("p[[", "END")),
        ("ABCD", ["ABCD", "BC"], ("A", "BC")),
        ("ababa!", ["ba", "aba"], ("", "aba")),  # same end: earlier start
        ("pABC", ["ABC", "AB"], ("p", "AB")),  # same start: shorter stop
        ("🙂東e\u0301!", ["東e\u0301", "e"], ("🙂東", "e")),
        ("p[[EN", ["[[END]]", "END"], ("p[[EN", None)),
        ("plain", ["", ""], ("plain", None)),
    ],
)
def test_first_completed_stop_for_every_segmentation(text, sequences, expected):
    assert _reference(text, sequences) == expected
    limit = max((len(s) - 1 for s in sequences if s), default=0)
    for mask in range(1 << (len(text) - 1)):
        cuts = [i for i in range(1, len(text)) if mask & (1 << (i - 1))]
        buffer = StopSequenceBuffer(sequences)
        emitted = ""
        for start, end in pairwise([0, *cuts, len(text)]):
            emitted += buffer.feed(text[start:end])
            assert buffer.feed("") == ""
            assert (emitted + buffer.pending, buffer.hit) == _reference(
                text[:end], sequences
            )
            assert len(buffer.pending) <= limit
        assert (emitted + buffer.feed("", final=True), buffer.hit) == expected


@pytest.mark.parametrize("seed", range(10))
def test_stop_buffer_matches_reference_for_arbitrary_fragmentation(seed):
    randomizer = random.Random(seed)
    sequences = ["ababac", "中🙂文", "aaaaab", "<END>"]
    text = (
        "".join(randomizer.choice("abx中文🙂<END>") for _ in range(2000))
        + sequences[seed % len(sequences)]
    )
    buffer = StopSequenceBuffer(sequences)
    emitted = ""
    offset = 0
    while offset < len(text):
        size = randomizer.randint(1, 31)
        chunk = text[offset : offset + size]
        offset += size
        emitted += buffer.feed(chunk)
    emitted += buffer.feed("", final=True)
    assert (emitted, buffer.hit) == _reference(text, sequences)


def test_long_nearly_matching_stop_does_not_lose_text():
    stop = "a" * 65536 + "b"
    buffer = StopSequenceBuffer([stop])
    text = "a" * 65536 + "c"
    assert buffer.feed(text) == text
    assert buffer.pending == "" and buffer.hit is None
