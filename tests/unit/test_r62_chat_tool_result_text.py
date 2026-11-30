"""Only object-shaped Chat tool results need a JSON decode."""

import json
from unittest.mock import patch

import pytest
from test_r12_chat_allowed_tools import sdk as sdk
from test_r21_chat_file_ref import _turn
from test_signed_part_roundtrip import PROMPT, route as route, signature, thought

from aistudio_api.api.dependencies import get_client
from aistudio_api.application import compat_openai
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import encode_request_body
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart


@pytest.mark.parametrize(
    "text",
    [
        "",
        " \t\r\n",
        "  A note about {braces}: 青.\n",
        ' \t[{"shade": "藍"}, true, null]\r\n',
        '  "quoted\\ntext" ',
        "-2.5",
        "true",
        "false",
        "null",
        # JSON permits only space, tab, CR and LF before an object.
        '\u00a0{"x": 1}',
        '\v{"x": 1}',
        '\f{"x": 1}',
        '\ufeff{"x": 1}',
    ],
)
def test_non_objects_keep_the_original_text_without_decoding(text):
    with patch.object(compat_openai.json, "loads", wraps=json.loads) as decode:
        result = compat_openai._openai_tool_content_to_response(text)
    decode.assert_not_called()
    assert result == {"result": text}
    assert result["result"] is text


@pytest.mark.parametrize(
    ("content", "decoded", "expected"),
    [
        ("\t\r\n {} ", "\t\r\n {} ", {}),
        (' {"n":1,"n":2}\n', ' {"n":1,"n":2}\n', {"n": 2}),
        (" {bad} ", " {bad} ", {"result": " {bad} "}),
        ('{"n":1} note', '{"n":1} note', {"result": '{"n":1} note'}),
        (
            [{"type": "text", "text": " {"}, {"type": "text", "text": '"a":true}'}],
            ' {\n"a":true}',
            {"a": True},
        ),
        (
            [
                {"type": "text", "text": " ["},
                {"type": "other", "text": "ignored"},
                {"type": "text", "text": ""},
                {"type": "text", "text": "null] "},
            ],
            None,
            {"result": " [\nnull] "},
        ),
        (None, None, {"result": ""}),
    ],
)
def test_object_decoding_and_block_joining_are_unchanged(content, decoded, expected):
    with patch.object(compat_openai.json, "loads", wraps=json.loads) as decode:
        result = compat_openai._openai_tool_content_to_response(content)
    if decoded is None:
        decode.assert_not_called()
    else:
        decode.assert_called_once_with(decoded)
    assert result == expected


def test_non_syntax_errors_from_the_object_decoder_still_propagate():
    with (
        patch.object(compat_openai.json, "loads", side_effect=ValueError("fixture")),
        pytest.raises(ValueError, match="fixture"),
    ):
        compat_openai._openai_tool_content_to_response("{}")


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "sse"])
async def test_signed_sdk_continuation_preserves_exact_result_wire(route, sdk, stream):
    owned = [
        thought("Check the catalog.", "plan"),
        *(
            AistudioPart(
                function_call=(f"read_{key}", {"key": key}, key),
                thought_signature=signature(key),
            )
            for key in "ABC"
        ),
    ]
    array = ' \t[ { "name": "藍" }, 2, null ]\r\n'
    note = "  café {note}\n"
    record = {"id": "C", "values": [True, None, 2, "青"]}
    prompt = AistudioContent.from_user_prompt(PROMPT["content"])
    results = AistudioContent(
        "user",
        [
            AistudioPart(function_response=("read_C", {"result": note}, "C")),
            AistudioPart(function_response=("read_B", {"result": array}, "B")),
            AistudioPart(function_response=("read_A", record, "A")),
        ],
    )
    expected = [[prompt], [prompt, AistudioContent("model", owned), results]]
    bodies = []

    async def prepare(*, contents, signature_migration, **options):
        body = encode_request_body(contents=contents, **options)
        oracle = encode_request_body(contents=expected[len(bodies)], **options)
        bodies.append((body.encode(), oracle.encode()))
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    route.wire.reply(*owned)
    first = await _turn(sdk, [PROMPT], stream)
    message = first.choices[0].message
    assert [c.id for c in message.tool_calls or []] == list("ABC")

    # Echo the stock SDK's own message, then ordinary, inert results in reverse
    # order. The deprecated function role identifies its call only by name.
    route.wire.reply(AistudioPart(text="Done."))
    reply = await _turn(
        sdk,
        [
            PROMPT,
            message,
            {"role": "function", "name": "read_C", "content": note},
            {"role": "tool", "tool_call_id": "B", "content": array},
            {
                "role": "tool",
                "tool_call_id": "A",
                "content": [
                    {"type": "text", "text": '\n {"id": "C",'},
                    {"type": "text", "text": '"values": [true, null, 2, "青"]}\t'},
                ],
            },
        ],
        stream,
    )
    assert reply.choices[0].message.content == "Done."
    assert len(bodies) == 2
    for actual, wanted in bodies:
        assert actual == wanted
