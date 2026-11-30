"""Public SDK stop results must not depend on positional text Part boundaries."""

import anthropic
import openai
import pytest
from test_ordered_tool_routes import chunk, wire
from test_r35_claude_structured_output import _capture
from test_signed_part_roundtrip import (
    _claude_sdk_turn,
    route as route,
    thought,
    turn_params,
)

from aistudio_api.infrastructure.gateway.wire_spec import (
    GenerationConfigIndex,
    TopLevelIndex,
)
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_LEAD = "東🙂e\u0301 "


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "sse"])
@pytest.mark.parametrize("protocol", ["chat", "claude"])
@pytest.mark.parametrize(
    "pieces",
    [(_LEAD + "[[END]] tail",), ("東🙂e", "\u0301 [[EN", "", "D", "]] tail")],
    ids=["one-part", "split-with-empty"],
)
@pytest.mark.parametrize(
    ("stops", "winner", "visible"),
    [
        (["[[END]]", "END"], "END", _LEAD + "[["),
        (["END", "[[END"], "[[END", _LEAD),
        (["END]]", "END"], "END", _LEAD + "[["),
    ],
    ids=["nested", "same-end", "same-start"],
)
async def test_adjacent_text_stop_completion(
    route, protocol, stream, pieces, stops, winner, visible
):
    sent, prepared, options = _capture(route)
    # Feed the real positional decoder in memory, with usage and non-text
    # payloads after the accepted stop.
    route.wire.raw = wire(
        *(chunk([AistudioPart(text=p).to_wire()]) for p in pieces),
        [
            *chunk(
                [
                    thought("Later thought.", "later").to_wire(),
                    AistudioPart(function_call=("lookup", {}, "A")).to_wire(),
                ],
                1,
            ),
            None,
            [8, 3, 11],
        ],
    )
    params = turn_params(protocol)
    field = "stop" if protocol == "chat" else "stop_sequences"
    params[field] = stops
    if protocol == "claude":
        async with anthropic.AsyncAnthropic(
            base_url="http://fixture.invalid", **options
        ) as sdk:
            message = await _claude_sdk_turn(sdk, params, stream)
        assert (message.stop_reason, message.stop_sequence) == ("stop_sequence", winner)
        assert all(block.type == "text" for block in message.content)
        assert "".join(block.text for block in message.content) == visible
        assert (message.usage.input_tokens, message.usage.output_tokens) == (8, 3)
    else:
        async with openai.AsyncOpenAI(
            base_url="http://fixture.invalid/v1", **options
        ) as sdk:
            if stream:
                async with sdk.chat.completions.stream(
                    **params, stream_options={"include_usage": True}
                ) as events:
                    chat = await events.get_final_completion()
            else:
                chat = await sdk.chat.completions.create(**params)
        (choice,) = chat.choices
        assert (choice.finish_reason, choice.message.content) == ("stop", visible)
        assert not choice.message.tool_calls
        thought_fields = {"reasoning_content", "reasoning_details", "extra_content"}
        assert thought_fields.isdisjoint(choice.message.model_dump(exclude_none=True))
        assert chat.usage and (
            chat.usage.prompt_tokens,
            chat.usage.completion_tokens,
            chat.usage.total_tokens,
        ) == (8, 3, 11)

    (request,), (body,) = sent, prepared
    assert request[field] == stops
    assert (
        body[TopLevelIndex.GENERATION_CONFIG][GenerationConfigIndex.STOP_SEQUENCES]
        == stops
    )
