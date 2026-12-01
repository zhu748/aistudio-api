"""The native SDK's search markers must select the same wire tool as REST."""

import base64
import json

import pytest
from google.genai import types
from test_r17_native_tool_media import _sdk
from test_r64_responses_instruction_receipt import bodies as bodies
from test_signed_part_roundtrip import MODEL, _native_parts, route as route, signature

from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_IMAGE = "gemini-3.1-flash-image-preview"


def _search(**fields):
    return {"googleSearch": {"searchTypes": fields}}


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "stream"])
@pytest.mark.parametrize("model", [_IMAGE, MODEL])
@pytest.mark.parametrize(
    ("selection", "wire_types", "equivalents"),
    [
        pytest.param(
            types.SearchTypes(image_search=types.ImageSearch()),
            [None, []],
            [
                _search(imageSearch={}),
                _search(imageSearch=False, web_search={"unknown": True}),
                _search(image_search={}, webSearch=None, web_search={}),
            ],
            id="image",
        ),
        pytest.param(
            types.SearchTypes(web_search=types.WebSearch()),
            [[]],
            [
                _search(webSearch={}),
                _search(imageSearch=None, image_search={}),
                _search(image_search=[]),
                _search(image_search={"unknown": True}),
                {"googleSearch": {"search_types": {"image_search": {}}}},
                {**_search(image_search={}), "googleSearchRetrieval": {}},
            ],
            id="web",
        ),
        pytest.param(
            types.SearchTypes(
                web_search=types.WebSearch(), image_search=types.ImageSearch()
            ),
            [[], []],
            [
                _search(webSearch={}, imageSearch={}),
                _search(web_search={}, imageSearch=[]),
                _search(webSearch={}, image_search={}),
            ],
            id="both",
        ),
    ],
)
async def test_native_sdk_search_types_match_rest_wire(
    route, bodies, selection, wire_types, equivalents, model, stream
):
    requests = []

    async def receipt(request):
        requests.append(request)

    route.raw.event_hooks["request"].append(receipt)
    owner = signature("fixture swatch")
    route.wire.reply(AistudioPart(text="Blue.", thought_signature=owner))
    config = types.GenerateContentConfig(
        tools=[types.Tool(google_search=types.GoogleSearch(search_types=selection))],
        automatic_function_calling=types.AutomaticFunctionCallingConfig(disable=True),
    )
    async with _sdk(route) as sdk:
        if stream:
            frames = [
                frame
                async for frame in await sdk.models.generate_content_stream(
                    model=model, contents="What color?", config=config
                )
            ]
        else:
            frames = [
                await sdk.models.generate_content(
                    model=model, contents="What color?", config=config
                )
            ]
        assert [part for frame in frames for part in _native_parts(frame)] == [
            types.Part(text="Blue.", thought_signature=base64.b64decode(owner))
        ]
        (request,) = requests
        payload = json.loads(request.content)
        assert payload["tools"] == [_search(**selection.model_dump(exclude_none=True))]
        (sdk_wire,) = bodies
        assert sdk_wire[TopLevelIndex.TOOLS] == [
            [None, None, None, [None, wire_types if model == _IMAGE else [[]]]]
        ]
        for tool in equivalents:
            response = await route.raw.post(
                request.url, json={**payload, "tools": [tool]}
            )
            assert response.status_code == 200 and response.text.count("Blue.") == 1
            assert bodies[-1] == sdk_wire
