"""Count uses the URL-selected variant's base without generating or injecting tools."""

import json
from unittest.mock import Mock, call

import pytest
from google import genai
from google.genai import types
from test_r41_native_count_failure_mapping import wire as wire
from test_r44_native_count_declarations import count_route as count_route

from aistudio_api.application import anti_truncation as variants
from aistudio_api.infrastructure.gateway.session import COUNT_TOKENS_URL
from aistudio_api.infrastructure.request_history import request_history

IMAGE = "gemini-3.1-flash-image"
TEXT = "gemini-3.1-pro-preview"
SIG = "b2ZmbGluZQ=="


@pytest.fixture
def selected(monkeypatch):
    read = Mock(
        return_value={"model_variants": {"enabled": True, "models": [IMAGE, TEXT]}}
    )
    monkeypatch.setattr(variants, "get_anti_truncation_settings", read)
    return read


def path(name):
    return f"/v1beta/models/{name}:countTokens"


def wire_body(send):
    assert send.await_args.kwargs["url"] == COUNT_TOKENS_URL
    return json.loads(send.await_args.kwargs["body"])


@pytest.mark.parametrize("suffix", ["-at", "-at-stream", "[防截断]"])
@pytest.mark.parametrize("base", [IMAGE, TEXT])
async def test_sdk_model_tail_matches_base(count_route, selected, base, suffix):
    raw, account, send = count_route
    sdk = genai.Client(
        api_key="fixture",
        http_options=types.HttpOptions(
            base_url="http://fixture.invalid",
            httpx_async_client=raw,
            api_version="v1beta",
        ),
    )
    history = [
        types.Content(role="user", parts=[types.Part(text="Question")]),
        types.Content(
            role="model",
            parts=[
                types.Part(
                    inline_data=types.Blob(mime_type="image/png", data=b"x"),
                    thought_signature=b"offline",
                )
                if base == IMAGE
                else types.Part(text="Prefix", thought_signature=b"offline")
            ],
        ),
    ]
    original = None
    async with sdk.aio as client:
        for name in (base, base + suffix):
            count = await client.models.count_tokens(model=name, contents=history)
            assert count.total_tokens == 19
            body = wire_body(send)
            assert body[0] == "models/" + base
            assert [turn[1] for turn in body[1]] == ["user", "model"]
            assert SIG in body[1][-1][0][0]
            if name == base:
                original = body
                selected.assert_not_called()
            else:
                assert body == original
    selected.assert_called_once_with()
    assert account.await_args_list == [call(0, model="models/" + base)] * 2


@pytest.mark.parametrize(
    ("name", "enabled", "reads"),
    [(TEXT + "-at", False, 1), ("MiXeD-at", True, 1), ("MiXeD", True, 0)],
)
async def test_nonselected_is_literal(count_route, selected, name, enabled, reads):
    raw, account, send = count_route
    selected.return_value["model_variants"]["enabled"] = enabled
    response = await raw.post(
        path(name), json={"contents": [{"parts": [{"text": "One"}]}]}
    )
    assert response.status_code == 200
    assert wire_body(send) == ["models/" + name, [[[[None, "One"]], "user"]]]
    account.assert_awaited_once_with(0, model="models/" + name)
    assert selected.call_count == reads


async def test_wrapped_retry_and_history(count_route, wire, selected):
    raw, account, send = count_route
    _, switch = wire
    switch.return_value = True
    send.side_effect = [(401, b"unauthenticated"), (200, b"[19,[]]")]
    base = "models/" + TEXT
    requested = TEXT + "-at"
    response = await raw.post(
        path(requested),
        json={
            "contents": [{"parts": [{"text": "Outer"}]}],
            "generate_content_request": {
                "model": IMAGE,
                "contents": [{"parts": [{"text": "Inner"}]}],
                "system_instruction": {"parts": [{"text": "System"}]},
            },
        },
    )
    assert response.status_code == 200
    assert wire_body(send) == [
        base,
        [[[[None, t]], "user"] for t in ("System", "Outer")],
    ]
    assert account.await_args_list == [call(i, model=base) for i in (0, 1)]
    assert switch.await_args.kwargs["model"] == base
    selected.assert_called_once_with()
    row = request_history().get(response.headers["x-request-id"])
    assert row is not None
    assert (row["requested_model"], row["model"]) == ("models/" + requested, base)


@pytest.mark.parametrize(
    ("contents", "expected", "reads"),
    [
        ([], "contents is required", 0),
        (
            [
                {
                    "parts": [
                        {
                            "fileData": {
                                "fileUri": "files/fixture",
                                "mimeType": "image/png",
                            }
                        }
                    ]
                }
            ],
            "fileData is not supported",
            1,
        ),
        (
            [
                {
                    "role": "model",
                    "parts": [
                        {"inlineData": {"mimeType": "image/png", "data": "eA=="}}
                    ],
                }
            ],
            "functionDeclarations",
            1,
        ),
    ],
)
async def test_preflight_priorities(count_route, selected, contents, expected, reads):
    raw, account, send = count_route
    requested = IMAGE + "-at"
    response = await raw.post(
        path(requested),
        json={
            "generateContentRequest": {
                "model": "unrelated",
                "contents": contents,
                "tools": [{"functionDeclarations": [{"name": "fixture"}]}],
            }
        },
    )
    assert (
        response.status_code == 400 and expected in response.json()["error"]["message"]
    )
    assert selected.call_count == reads
    account.assert_not_awaited()
    send.assert_not_awaited()
    row = request_history().get(response.headers["x-request-id"])
    assert row is not None
    assert row["requested_model"] == row["model"] == "models/" + requested


async def test_signed_ordinary_history_is_not_an_alias(count_route, selected):
    raw, account, send = count_route
    name = "gemini-3.8-flash"
    body = {
        "contents": [
            {"role": "user", "parts": [{"text": "Question"}]},
            {"role": "model", "parts": [{"text": "Answer", "thoughtSignature": SIG}]},
            {"role": "user", "parts": [{"text": "Continue"}]},
        ],
        "generateContentRequest": {"model": TEXT + "-at", "contents": []},
    }
    response = await raw.post(path(name), json=body)
    assert response.status_code == 200
    model, contents = wire_body(send)
    assert model == "models/" + name
    assert [turn[1] for turn in contents] == ["user", "model", "user"]
    assert SIG in contents[1][0][0] and "Answer" in contents[1][0][0]
    account.assert_awaited_once_with(0, model=model)
    selected.assert_not_called()
