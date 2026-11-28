"""In-band provider errors are not generated content or successful completions."""

import json
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import anthropic
import httpx
import openai
import pytest
import test_ordered_tool_routes as wire
from google.genai import errors
from test_compat_media_routes import _client_options
from test_r17_native_tool_media import _sdk
from test_signed_part_roundtrip import MODEL, turn_params

from aistudio_api.application import api_service_gemini as gem
from aistudio_api.application.anti_truncation import ModelVariantResolution
from aistudio_api.config import settings
from aistudio_api.domain.errors import AuthError, RequestError, UsageLimitExceeded
from aistudio_api.infrastructure.gateway.client import AIStudioClient, PreparedRequest

_MESSAGE = "Fixture category is invalid"
_URL = "http://fixture.invalid"
wire_source = wire.wire_source


def _json_error(code):
    return json.dumps({"error": {"code": code, "message": _MESSAGE}}).encode()


def _compact(code):
    return b")]}'\n" + json.dumps([None, [code, _MESSAGE]]).encode()


def _generate(raw):
    client = AIStudioClient.__new__(AIStudioClient)
    source = Mock(send_request=AsyncMock(return_value=(200, raw)))
    client._session = source
    turn = Mock()
    prepared = PreparedRequest(
        url=_URL + "/GenerateContent", headers={}, body="[]", model_turn=turn
    )
    return client.generate_content(model=MODEL, prepared=prepared), source, turn


@pytest.fixture
async def route(wire_source, monkeypatch):
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(gem.runtime_state, "account_service", None)
    monkeypatch.setattr(gem.runtime_state, "record", Mock())
    monkeypatch.setattr(gem, "record_rotator_event", Mock())
    monkeypatch.setattr(gem, "try_switch_account", AsyncMock(return_value=False))
    monkeypatch.setattr(gem, "get_max_retries", lambda: 3)
    monkeypatch.setattr(gem, "random", SimpleNamespace(uniform=lambda *_: 0))
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(wire.app), base_url=_URL
    ) as raw:
        yield SimpleNamespace(wire=wire_source, app=wire.app, raw=raw)


@pytest.mark.parametrize("payload", [_json_error(400), _compact(3)])
@pytest.mark.parametrize("protocol", wire.PROTOCOLS)
async def test_unary_sdk_reports_invalid_request(route, protocol, payload):
    send = AsyncMock(return_value=(200, payload))
    route.wire.send_request = send
    params = turn_params(protocol)
    if protocol == "native":
        async with _sdk(route) as sdk:
            with pytest.raises(errors.ClientError, match=_MESSAGE) as genai_error:
                await sdk.models.generate_content(model=MODEL, contents="Fixture.")
        assert (genai_error.value.code, genai_error.value.status) == (
            400,
            "INVALID_ARGUMENT",
        )
    elif protocol == "claude":
        async with anthropic.AsyncAnthropic(
            base_url=_URL, **_client_options(route)
        ) as sdk:
            with pytest.raises(
                anthropic.BadRequestError, match=_MESSAGE
            ) as claude_error:
                await sdk.messages.create(**params)
        assert claude_error.value.status_code == 400
    else:
        async with openai.AsyncOpenAI(
            base_url=_URL + "/v1", **_client_options(route)
        ) as sdk:
            with pytest.raises(openai.BadRequestError, match=_MESSAGE) as openai_error:
                if protocol == "chat":
                    await sdk.chat.completions.create(**params)
                else:
                    await sdk.responses.create(**params)
        assert openai_error.value.status_code == 400
    send.assert_awaited_once()


@pytest.mark.parametrize("delivery", ["unary", "buffered-stream", "true-stream"])
@pytest.mark.parametrize("status", [400, 503])
async def test_chat_sdk_retries_only_transient_before_delivery(
    route, monkeypatch, delivery, status
):
    success = wire.wire(wire.chunk([wire.text("Recovered.")], 1))
    replies = iter([_json_error(status), success])
    sent = []

    async def send(**_kwargs):
        sent.append("unary")
        return 200, next(replies)

    async def stream(**_kwargs):
        sent.append("stream")
        yield "status", 200
        yield "chunk", next(replies)

    route.wire.send_request = send
    route.wire.send_streaming_request = stream
    if delivery == "buffered-stream":
        monkeypatch.setattr(
            gem,
            "resolve_model_variant",
            lambda model: ModelVariantResolution(model, False, True),
        )
    async with openai.AsyncOpenAI(
        base_url=_URL + "/v1", **_client_options(route)
    ) as sdk:

        async def finish():
            params = turn_params("chat")
            if delivery == "unary":
                return await sdk.chat.completions.create(**params)
            async with sdk.chat.completions.stream(**params) as events:
                return await events.get_final_completion()

        if status == 400:
            with pytest.raises(openai.APIError, match=_MESSAGE):
                await finish()
        else:
            choice = (await finish()).choices[0]
            assert (choice.finish_reason, choice.message.content) == (
                "stop",
                "Recovered.",
            )
    assert sent == ["stream" if delivery == "true-stream" else "unary"] * (
        1 if status == 400 else 2
    )


@pytest.mark.parametrize(
    ("raw", "error"),
    [
        (_compact(14), RequestError),
        (_json_error(7), AuthError),
        (_json_error(429), UsageLimitExceeded),
    ],
)
async def test_explicit_failure_never_triggers_success_followup_or_capture(raw, error):
    request, source, turn = _generate(raw)
    with pytest.raises(error, match=_MESSAGE) as exc:
        await request
    if isinstance(exc.value, RequestError):
        assert exc.value.status == 503
    source.schedule_browser_counttokens_followup.assert_not_called()
    turn.capture.assert_not_called()


@pytest.mark.parametrize(
    "raw",
    [
        b'{"metadata":{"error":{"code":400,"message":"decoy"}}}',
        b'{"error":{"code":400,"message":"decoy"},"candidates":[]}',
        b'[null,[null,[3,"dimension label"]]]',
        b'[null,[3,"decoy"],null]',
        b'[null,[3,"decoy",{}]]',
        b'[3,"not a boxed error"]',
        b'[{"error":{"code":400,"message":"inside another list"}}]',
        b'[,[3,"invalid JSON"]]',
        b'[null,[3,"truncated"]',
        b'{"error":{"code":503,"message":"trailing junk"}}\njunk',
        b"{}",
        b"[]",
        _compact(0),
        _compact(2),
        _compact(17),
        _json_error(399),
        _json_error(600),
        _json_error(True),
        _json_error(400.0),
        _json_error("503"),
        b'{"error":{"code":400,"message":"  "}}',
        b'{"error":{"code":400,"message":{"text":"not a message"}}}',
    ],
)
async def test_unknown_or_partial_envelope_is_not_a_new_error(raw):
    request, _source, _turn = _generate(raw)
    output = await request
    assert not output.candidates and not output.usage and not output.response_id


async def test_metadata_and_real_parts_are_not_error_wrappers():
    meter = [None, None, [13, 0, 13, None, [[3, "measure label"]]]]
    request, _source, _turn = _generate(json.dumps(meter).encode())
    output = await request
    assert output.usage["total_tokens"] == 13 and not output.candidates

    literal = _json_error(400).decode()
    args = {"shape": [None, [3, "dimension label"]]}
    parts = [
        wire.text(literal),
        wire.call("example", args, "fixture", signature="opaque"),
    ]
    # A second document next to real wire data is not a standalone error either.
    request, source, turn = _generate(
        wire.wire(wire.chunk(parts, 1)) + b"\n" + _json_error(503)
    )
    (candidate,) = (await request).candidates
    assert candidate.text == literal and candidate.raw_parts == parts
    assert candidate.function_calls[0]["thought_signature"] == "opaque"
    source.schedule_browser_counttokens_followup.assert_called_once()
    turn.capture.return_value.finish.assert_called_once_with(1)


@pytest.mark.parametrize("finish", [2, 3])
async def test_finish_only_length_and_safety_stay_candidate_outcomes(finish):
    request, _source, _turn = _generate(wire.wire(wire.chunk([], finish)))
    (candidate,) = (await request).candidates
    assert not candidate.has_content and candidate.finish_reason == finish
