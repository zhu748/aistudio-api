"""Unary Responses inline images share their payload until the final text join."""

from types import SimpleNamespace

import openai
import pytest
from test_compat_media_routes import _PNG, _client_options
from test_ordered_tool_routes import chunk, wire
from test_signed_part_roundtrip import MODEL, route as route, signature, thought

from aistudio_api.api.response_models import (
    GeminiInlineDataResponse,
    GeminiPartResponse,
)
from aistudio_api.application.responses_service import _ResponsesOutputBuilder
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart


def test_unflushed_run_reuses_the_typed_payload():
    image = GeminiInlineDataResponse(mimeType="image/png", data=_PNG["A"])
    builder = _ResponsesOutputBuilder()
    builder.add_part(GeminiPartResponse(text="A:", inlineData=image), allow_tools=False)
    # The payload must not also appear inside a prebuilt Markdown string.
    assert builder._buffer == [
        "A:",
        "\n\n![image](data:image/png;base64,",
        image.data,
        ")",
    ]
    assert builder._buffer[2] is image.data


def test_inline_formatting_finishes_before_closing_the_previous_item():
    class BadData:
        def __format__(self, spec):
            raise ValueError("unformattable fixture")

    builder = _ResponsesOutputBuilder()
    builder.add_part(
        GeminiPartResponse(text="", thought=True, thoughtSignature=signature("empty")),
        allow_tools=False,
    )
    with pytest.raises(ValueError, match="unformattable fixture"):
        builder.add_part(
            SimpleNamespace(
                inlineData=SimpleNamespace(mimeType="image/png", data=BadData())
            ),
            allow_tools=False,
        )
    assert not builder.output
    (previous,) = builder.build_output("incomplete")
    assert previous["type"] == "reasoning" and previous["status"] == "incomplete"


@pytest.mark.parametrize(
    ("finish", "reason"),
    [(1, None), (2, "max_output_tokens"), (3, "content_filter")],
    ids=["stop", "max-tokens", "safety"],
)
async def test_sdk_keeps_ordered_images_code_and_signed_owners(route, finish, reason):
    idea = thought("", "thinking owner")
    parts = [
        idea,
        AistudioPart(
            text="青: ",
            inline_data=("image/png", _PNG["A"]),
            thought_signature=signature("not a reasoning or function owner"),
        ),
        AistudioPart(text=" vs. "),
        AistudioPart(inline_data=("image/png", _PNG["B"])),
        AistudioPart(code_execution_result=("OUTCOME_OK", " done.")),
        AistudioPart(
            function_call=("describe", {}, "call-a"),
            thought_signature=signature("call"),
        ),
    ]
    route.wire.raw = wire(chunk([p.to_wire() for p in parts], finish))
    async with openai.AsyncOpenAI(
        base_url="http://fixture.invalid/v1", **_client_options(route)
    ) as client:
        reply = await client.responses.create(model=MODEL, input="Describe the colors.")
    assert reply.output_text == (
        f"青: \n\n![image](data:image/png;base64,{_PNG['A']}) vs. "
        f"\n\n![image](data:image/png;base64,{_PNG['B']}) done."
    )
    assert (
        reply.incomplete_details.reason if reply.incomplete_details else None
    ) == reason
    status = "incomplete" if reason else "completed"
    assert reply.status == status
    items = [item.model_dump(exclude_none=True) for item in reply.output]
    expected = [("reasoning", "completed"), ("message", status)]
    if reason is None:
        expected.append(("function_call", "completed"))
    assert [(i["type"], i["status"]) for i in items] == expected
    assert items[0]["summary"] == [{"type": "summary_text", "text": ""}]
    assert (
        items[0]["extra_content"]["google"]["thought_signature"]
        == idea.thought_signature
    )
    assert "extra_content" not in items[1]
    if reason is None:
        assert items[2]["call_id"] == "call-a"
        assert items[2]["extra_content"]["google"]["thought_signature"] == signature(
            "call"
        )
