"""Do not report successful generation when an active local function group vanished."""

import asyncio

import openai
import pytest
from fastapi.exceptions import RequestValidationError
from openai.types.responses import (
    FunctionToolParam,
    NamespaceToolParam,
    ResponseFailedEvent,
)
from openai.types.responses.namespace_tool_param import ToolFunction
from test_r12_chat_allowed_tools import sdk as sdk
from test_r14_responses_tool_metadata import _completed_responses, _metadata
from test_r15_result_owners import _call, _output
from test_r23_responses_state_refs import _turn
from test_r74_native_declaration_return_schema import sent as sent
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import MODEL, route as route

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app, validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_MEMBER = ToolFunction(type="function", name="read_paint_chip")
_GROUP = NamespaceToolParam(
    type="namespace", name="swatch_book", description="", tools=[_MEMBER]
)
_DIRECT = ToolFunction(
    type="function",
    name="read_paint_chip",
    description="Read the fixture color.",
    parameters={"type": "object", "properties": {"label": {"type": "string"}}},
    defer_loading=False,
    allowed_callers=["programmatic", "direct"],
)
_FLAT = FunctionToolParam(
    type="function",
    name="read_paint_chip",
    description="Unqualified fixture.",
    parameters={"type": "object"},
    strict=False,
)
_CUSTOM = {"type": "custom", "name": "write_caption"}
_PROMPT = "Compare the paint samples."
_MESSAGE = ": namespaced function tools are not supported; use distinct top-level functions if your client can dispatch them"


async def _normalization_error(sdk, stream, **fields):
    if not stream:
        with pytest.raises(openai.BadRequestError) as exc:
            await sdk.responses.create(model=MODEL, **fields)
        assert (exc.value.status_code, exc.value.type) == (400, "invalid_request_error")
        return exc.value.response.json()["error"]["message"]
    async with sdk.responses.stream(model=MODEL, **fields) as events:
        snapshots = [event async for event in events]
    assert [(event.type, event.sequence_number) for event in snapshots] == [
        ("response.created", 0),
        ("response.in_progress", 1),
        ("response.failed", 2),
    ]
    opened, _, failed = snapshots
    assert opened.type == "response.created" and isinstance(failed, ResponseFailedEvent)
    assert opened.response.id == failed.response.id
    assert failed.response.status == "failed" and not failed.response.output
    assert (
        failed.response.error is not None
        and failed.response.error.code == "invalid_prompt"
    )
    return failed.response.error.message


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("choice", [None, "auto", "required"])
async def test_active_namespace_rejected_before_provider_preparation(
    route, sdk, sent, stream, choice
):
    tools = (
        [_GROUP]
        if choice is None
        else [
            _FLAT,
            {**_GROUP, "tools": [_CUSTOM, {**_MEMBER, "defer_loading": True}, _DIRECT]},
            _GROUP,
        ]
    )
    field = "tools[0].tools[0]" if choice is None else "tools[1].tools[2]"
    selection = {} if choice is None else {"tool_choice": choice}
    assert (
        await _normalization_error(sdk, stream, input=_PROMPT, tools=tools, **selection)
        == field + _MESSAGE
    )
    assert not sent


async def test_committed_namespace_error_uses_the_original_response_lifecycle(
    route, sent, monkeypatch
):
    observer = _ASGIObserver()
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
    monkeypatch.setitem(
        app.dependency_overrides, get_client, route.app.dependency_overrides[get_client]
    )
    convert = routes_compat.responses_to_gemini_request

    async def after_heartbeat(req):
        await observer.heartbeat.wait()
        return await convert(req)

    monkeypatch.setattr(routes_compat, "responses_to_gemini_request", after_heartbeat)
    async with asyncio.timeout(5), observer.client() as client:
        message = await _normalization_error(
            client, True, input=_PROMPT, tools=[_GROUP]
        )
    assert observer.statuses == [200] and observer.heartbeat.is_set()
    assert message == "tools[0].tools[0]" + _MESSAGE and not sent


@pytest.mark.parametrize(
    "choice",
    [
        "none",
        {"type": "function", "name": "read_paint_chip"},
        {"type": "function", "name": "swatch_book.read_paint_chip"},
        {
            "type": "allowed_tools",
            "mode": "required",
            "tools": [{"type": "function", "name": "read_paint_chip"}],
        },
        {"type": "allowed_tools", "mode": "auto", "tools": []},
    ],
)
async def test_inactive_namespace_does_not_change_flat_catalog_or_wire(
    route, sdk, sent, choice
):
    receipts = []
    for tools in ([_FLAT], [_GROUP, _FLAT]):
        unary, terminal, final = await _completed_responses(
            sdk, tools=tools, tool_choice=choice
        )
        assert all(
            o.status == "completed" and o.output_text == "Blue."
            for o in (unary, terminal, final)
        )
        receipts.append(_metadata(unary))
    assert receipts[0] == receipts[1] and receipts[0][0] == [_FLAT]
    assert len(sent) == 4 and sent == [sent[0]] * 4


async def test_only_valid_immediate_local_declarations_are_checked(route, sdk, sent):
    children = [
        None,
        _CUSTOM,
        _GROUP,
        {"function": _MEMBER},
        {"type": "function", "name": "  "},
        *(
            {**_MEMBER, **changes}
            for changes in (
                {"defer_loading": True},
                {"defer_loading": "false"},
                {"defer_loading": 0},
                {"allowed_callers": ["programmatic"]},
                {"allowed_callers": []},
                {"allowed_callers": ["direct", "elsewhere"]},
                {"allowed_callers": "direct"},
                {"parameters": []},
                {"strict": 1},
                {"description": []},
            )
        ),
    ]
    placeholders = [
        {**_GROUP, "tools": children},
        {**_GROUP, "tools": []},
        {**_GROUP, "tools": _MEMBER},
        {**_GROUP, "description": None},
        {**_GROUP, "name": "  "},
        {"type": "namespace", "name": "swatch_book", "tools": [_MEMBER]},
    ]
    for tools in ([_FLAT], [*placeholders, _FLAT]):
        result = await sdk.responses.create(
            model=MODEL, input=_PROMPT, extra_body={"tools": tools}
        )
        assert result.status == "completed" and _metadata(result)[0] == [_FLAT]
    assert len(sent) == 2 and sent[0] == sent[1]


@pytest.mark.parametrize("stream", [False, True])
async def test_existing_preparation_errors_win_over_active_namespace(
    route, sdk, sent, stream
):
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    for fields, first in (
        ({"tools": [_GROUP, None]}, "1 validation error: tools.1:"),
        (
            {"previous_response_id": "fixture-prev", "background": True},
            "previous_response_id",
        ),
        ({"conversation": {"id": "con_fixture"}}, "conversation.id"),
        ({"prompt": {"id": "pmpt_fixture"}}, "prompt.id"),
        (
            {
                "input": [{"type": "item_reference", "id": "fixture"}],
                "background": True,
            },
            "input[0].id",
        ),
        ({"input": [], "background": True}, "background=true"),
        ({"input": None}, "input is required"),
        (
            {"input": [{"role": "developer", "content": "Be brief."}]},
            "input must contain at least one message",
        ),
        (
            {
                "input": [
                    {"type": "function_call", "name": "draft", "status": "in_progress"}
                ]
            },
            "input must contain at least one message",
        ),
        (
            {
                "input": [
                    {
                        "type": "function_call_output",
                        "output": [
                            {
                                "type": "input_file",
                                "file_data": "data:text/plain;base64,%%%%",
                            }
                        ],
                    }
                ]
            },
            "function_call_output.output[0].file_data",
        ),
    ):
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(sdk, stream, input=_PROMPT, tools=[_GROUP], extra_body=fields)
        assert exc.value.response.json()["error"]["message"].startswith(first)
    assert not sent


@pytest.mark.parametrize("stream", [False, True])
async def test_normalized_empty_history_keeps_its_existing_error(
    route, sdk, sent, stream
):
    # This separate check happens after conversion, including after stream headers.
    for tools in ([], [_GROUP]):
        assert (
            await _normalization_error(
                sdk, stream, input=[{"role": "user", "content": []}], tools=tools
            )
            == "请求没有系统提示或对话内容"
        )
    assert not sent


@pytest.mark.parametrize("stream", [False, True])
async def test_disabled_namespace_preserves_signed_import_and_exact_result_owner(
    route, sdk, sent, stream
):
    name, key = _MEMBER["name"], "fixture_chip"
    call, (signed,) = _call("responses", name, 2, key)
    result, (owned,) = _output("responses", "Blue.", name, key=key)
    items = [
        {"role": "user", "content": _PROMPT},
        {**call, "namespace": "swatch_book"},
        {**result, "name": "other", "namespace": "swatch_book"},
    ]
    for tools in ([], [_GROUP]):
        response = await _turn(
            sdk, stream, input=items, tools=tools, tool_choice="none"
        )
        assert response.output_text == "Blue." and response.status == "completed"
        assert sent[-1][TopLevelIndex.CONTENTS] == [
            [[AistudioPart(text=_PROMPT).to_wire()], "user"],
            [[signed.to_wire()], "model"],
            [[owned.to_wire()], "user"],
        ]
    assert len(sent) == 2 and sent[0] == sent[1]
