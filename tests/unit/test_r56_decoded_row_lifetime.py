"""The parser may suspend on a decoded row, not on a second copy of its wire text."""

import json
from inspect import getgeneratorlocals

import pytest

from aistudio_api.infrastructure.gateway.stream_parser import (
    IncrementalJSONStreamParser,
)

# A 1x1 blue PNG, split inside its base64 data so neither feed owns the full row.
_PIXEL = (
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNgYPgPAAEDAQAI"
    "icLsAAAAAElFTkSuQmCC"
)


@pytest.mark.parametrize("repair", [False, True], ids=["complete", "balanced-repair"])
def test_fragmented_row_released_before_consumer_resumes(repair: bool) -> None:
    caption = "blue\npixel" if repair else "blue pixel"
    parts = [[None, caption], [None, None, ["image/png", _PIXEL]]]
    expected = [[[[parts, "model"], 1]]]
    raw = json.dumps(expected).replace(r"\n", "\n")
    split = raw.index(_PIXEL) + len(_PIXEL) // 2
    parser = IncrementalJSONStreamParser()
    assert list(parser.feed("[[" + raw[:split])) == []
    rows = parser.feed(raw[split:] + ',["next"]]]')

    assert next(rows) == expected
    # Observe the suspended frame before pulling another row or closing it.
    # Look for the complete wire string, independent of the local variable name.
    assert raw not in getgeneratorlocals(rows).values()
    assert list(rows) == [["next"]]
    assert list(parser.finish()) == []


def test_unrepairable_row_keeps_original_decoder_error_on_resume() -> None:
    bad = "[1,broken]"
    parser = IncrementalJSONStreamParser()
    rows = parser.feed("[[[0]," + bad + "]]")
    assert next(rows) == [0]
    with pytest.raises(json.JSONDecodeError) as original:
        json.loads(bad)
    with pytest.raises(json.JSONDecodeError) as streamed:
        next(rows)
    assert streamed.value.args == original.value.args
    assert (streamed.value.doc, streamed.value.pos) == (bad, original.value.pos)
    assert streamed.value.__cause__ is None
