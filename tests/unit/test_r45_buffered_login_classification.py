"""Login-page markers in generated content are data, not authentication failures."""

import json
from typing import cast
from unittest.mock import AsyncMock

import pytest
import test_ordered_tool_routes as wire
from test_r40_buffered_error_envelope import (
    _generate,
    route as route,
    wire_source as wire_source,
)

from aistudio_api.application import api_service_gemini as gem
from aistudio_api.application.anti_truncation import ModelVariantResolution
from aistudio_api.domain.errors import SessionExpiredError, TransportError

_ANSWER = "ServiceLogin is not the same page as https://aistudio.google.com/welcome."
_JSON_LOGIN = b'{"error":{"code":401,"message":"Sign-in required"}}'
_HTML_LOGIN = b"<!DOCTYPE html><html>Go to accounts.google.com/v3/signin.</html>"


@pytest.mark.parametrize("buffered_stream", [False, True], ids=["json", "buffered-sse"])
@pytest.mark.parametrize("payload", ["answer", "login-page", "auth-error"])
async def test_native_reply_does_not_confuse_generated_text_with_login(
    route, monkeypatch, buffered_stream, payload
):
    if buffered_stream:
        monkeypatch.setattr(
            gem,
            "resolve_model_variant",
            lambda model: ModelVariantResolution(model, False, True),
        )
    body = {
        "answer": wire.wire(wire.chunk([wire.text(_ANSWER)], 1)),
        "login-page": _HTML_LOGIN,
        "auth-error": _JSON_LOGIN,
    }[payload]
    send = AsyncMock(return_value=(200, body))
    route.wire.send_request = send
    path, req = wire.input_request("native", buffered_stream)
    reply = await route.raw.post(path, json=req, headers={"X-Anti-Truncation": "0"})
    if buffered_stream:
        assert reply.status_code == 200
        frames = wire.sse_events(reply.text)
        if payload == "answer":
            assert not any("error" in frame for frame in frames)
            (result,) = frames
        else:
            (result,) = [frame for frame in frames if "error" in frame]
    else:
        assert reply.status_code == (200 if payload == "answer" else 401)
        result = reply.json()
    send.assert_awaited_once()
    if payload == "answer":
        (candidate,) = result["candidates"]
        assert candidate["finishReason"] == "STOP"
        assert candidate["content"]["parts"] == [{"text": _ANSWER}]
        cast(AsyncMock, gem.try_switch_account).assert_not_awaited()
    else:
        assert (result["error"]["code"], result["error"]["status"]) == (
            401,
            "UNAUTHENTICATED",
        )
        cast(AsyncMock, gem.try_switch_account).assert_awaited_once()


@pytest.mark.parametrize("thought", [False, True])
async def test_candidate_text_without_finish_is_still_generated_data(thought):
    text = "The documented entry is https://accounts.google.com/v3/signin."
    raw = b")]}'\n" + wire.wire(wire.chunk([wire.text(text, thought=thought)]))
    request, _source, _turn = _generate(raw)
    (candidate,) = (await request).candidates
    assert (candidate.thinking if thought else candidate.text) == text
    assert candidate.finish_reason is None


def _finish_message(reason):
    # Candidate[3] is the finish message. No part, not even an empty text part.
    return wire.wire([[[None, reason, None, "ServiceLogin"]]])


@pytest.mark.parametrize("reason", [1, 2, 3, 18])
async def test_known_finish_only_is_a_candidate_outcome(reason):
    request, _source, _turn = _generate(_finish_message(reason))
    (candidate,) = (await request).candidates
    assert not candidate.has_content and candidate.finish_reason == reason
    assert candidate.finish_message == "ServiceLogin"


@pytest.mark.parametrize(
    ("raw", "expected"),
    [
        (b"https://aistudio.google.com/welcome", SessionExpiredError),
        (b'{"redirect":"https://aistudio.google.com/welcome"}', SessionExpiredError),
        (b'["https://accounts.google.com/v3/signin"]', SessionExpiredError),
        (b')]}\'\n[null,[16,"Unauthorized"]]', SessionExpiredError),
        (b"broken JSON [ ServiceLogin", SessionExpiredError),
        (rb'["ServiceLogin\udc00"]', SessionExpiredError),
        (
            wire.wire([[], None, [6, 1, 7], None, None, None, None, "ServiceLogin"]),
            SessionExpiredError,
        ),
        (
            wire.wire([None, None, [6, 1, 7], None, None, None, None, "ServiceLogin"]),
            SessionExpiredError,
        ),
        (_finish_message(None), SessionExpiredError),
        (_finish_message(0), SessionExpiredError),
        (_finish_message(22), SessionExpiredError),
        (_finish_message(999), SessionExpiredError),
        (
            _HTML_LOGIN + b"\n" + wire.wire(wire.chunk([wire.text("in a script")], 1)),
            SessionExpiredError,
        ),
        (
            b"<html>ordinary page\n"
            + wire.wire(wire.chunk([wire.text("in a script")], 1)),
            TransportError,
        ),
        (b"ServiceLogin \xff", TransportError),
        (b" \t\n", TransportError),
    ],
)
async def test_unconfirmed_or_invalid_reply_still_blocks_before_success(raw, expected):
    request, source, turn = _generate(raw)
    with pytest.raises(expected):
        await request
    source.schedule_browser_counttokens_followup.assert_not_called()
    turn.capture.assert_not_called()


@pytest.mark.parametrize(
    "first_record",
    [
        b"https://aistudio.google.com/welcome",
        b'{"redirect":"https://aistudio.google.com/welcome"}',
        b'["https://aistudio.google.com/welcome"]',
        b'[["https://aistudio.google.com/welcome"]]',
        b'[null,[16,"Not authorized"]]',
        b'[\n null,\n [16,"Not authorized"]\n]',
        b"[broken diagnostic",
    ],
)
async def test_example_after_non_generation_header_is_not_a_generated_reply(
    first_record,
):
    sample = wire.wire(wire.chunk([wire.text("Example describing ServiceLogin")], 1))
    request, source, turn = _generate(first_record + b"\n" + sample)
    with pytest.raises(SessionExpiredError):
        await request
    source.schedule_browser_counttokens_followup.assert_not_called()
    turn.capture.assert_not_called()


@pytest.mark.parametrize("layout", ["pretty", "ndjson-content", "ndjson-metadata"])
async def test_framed_generation_arrays_keep_their_normal_output(layout):
    first = (
        [None, None, [4, 0, 4]]
        if layout == "ndjson-metadata"
        else wire.chunk([wire.text("Introduction: ")])
    )
    last = wire.chunk([wire.text(_ANSWER)], 1)
    body = (
        json.dumps([[first, last]], indent=2)
        if layout == "pretty"
        else "\n".join(map(json.dumps, (first, last)))
    )
    request, _source, _turn = _generate(("\u00a0)]}'\n\t" + body).encode())
    output = await request
    expected = _ANSWER if layout == "ndjson-metadata" else "Introduction: " + _ANSWER
    assert output.text == expected and output.candidates[0].finish_reason == 1
