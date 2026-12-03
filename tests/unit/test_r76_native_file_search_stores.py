"""Source-backed native File Search must not silently become an ordinary answer."""

import json
from unittest.mock import AsyncMock

import pytest
from fastapi.exceptions import RequestValidationError
from google.genai import errors, types
from test_r17_native_tool_media import _sdk
from test_r72_native_tool_observation_flag import _generate
from test_r74_native_declaration_return_schema import _error, sent as sent
from test_signed_part_roundtrip import MODEL, route as route, signature

from aistudio_api.api.app import validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.schemas import GeminiGenerateContentRequest, GeminiTool
from aistudio_api.application.chat_service import normalize_gemini_request
from aistudio_api.infrastructure.gateway.wire_codec import TOOLS_TEMPLATES
from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_METHODS = ("generateContent", "streamGenerateContent")
_PATH = f"/v1beta/models/{MODEL}:"
_STORE = "fileSearchStores/private-fixture"
_FILTER = "tag = private-fixture"
_STORES = {"fileSearchStoreNames": [_STORE], "metadataFilter": _FILTER}
_SEARCH = {"fileSearch": _STORES}
_CONTENTS = [{"parts": [{"text": "What color?"}]}]
_DIAG = ".fileSearch.fileSearchStoreNames: this proxy cannot search the specified file stores"
_FUNCTIONS = {"functionDeclarations": [{"name": "skip"}, {"name": "file_search"}]}


@pytest.mark.parametrize("method", _METHODS)
async def test_stock_sdk_source_backed_tool_fails_before_provider_preparation(
    route, sent, method
):
    receipts = []

    async def receipt(response):
        receipts.append((json.loads(response.request.content), response.status_code))

    route.raw.event_hooks["response"].append(receipt)
    config = types.GenerateContentConfig(
        tools=[
            types.Tool(
                function_declarations=[types.FunctionDeclaration(name="swatch")]
            ),
            types.Tool(
                file_search=types.FileSearch(
                    file_search_store_names=[_STORE], top_k=4, metadata_filter=_FILTER
                )
            ),
        ],
        tool_config=types.ToolConfig(
            function_calling_config=types.FunctionCallingConfig(
                mode=types.FunctionCallingConfigMode.ANY,
                allowed_function_names=["swatch"],
            )
        ),
        automatic_function_calling=types.AutomaticFunctionCallingConfig(disable=True),
    )
    async with _sdk(route) as sdk:
        with pytest.raises(errors.APIError) as exc:
            await _generate(sdk, method, config)
    ((receipt_body, status),) = receipts
    # The SDK can reorder declarations and serialize nested options in snake case.
    ((ti, options),) = [
        (i, tool["fileSearch"])
        for i, tool in enumerate(receipt_body["tools"])
        if "fileSearch" in tool
    ]
    assert options.get(
        "fileSearchStoreNames", options.get("file_search_store_names")
    ) == [_STORE]
    assert status == (400 if method == "generateContent" else 200)
    assert (exc.value.code, exc.value.status, exc.value.message) == (
        400,
        "INVALID_ARGUMENT",
        f"tools[{ti}]" + _DIAG,
    )
    assert not sent


@pytest.mark.parametrize("method", _METHODS)
async def test_first_effective_sources_report_canonical_field_only(route, sent, method):
    for outer in ("fileSearch", "file_search"):
        for inner in ("fileSearchStoreNames", "file_search_store_names"):
            # Recognize requested sources, without guessing resource-name syntax.
            selected = {
                outer: {
                    inner: [None, 3, "  ", "private-fixture"],
                    "metadata_filter": _FILTER,
                }
            }
            tools = [{"fileSearch": {"topK": 2}}, _FUNCTIONS, selected, _SEARCH]
            response = await route.raw.post(
                _PATH + method, json={"contents": _CONTENTS, "tools": tools}
            )
            assert _error(response) == {
                "code": 400,
                "status": "INVALID_ARGUMENT",
                "message": "tools[2]" + _DIAG,
            }
            assert "private-fixture" not in response.text
    assert not sent


@pytest.mark.parametrize("method", _METHODS)
async def test_absent_malformed_and_shadowed_options_keep_client_tool_owners(
    route, sent, method
):
    owner = signature("client-owned call")
    function = {"name": "file_search", "id": "A"}
    contents = [
        *_CONTENTS,
        {
            "role": "model",
            "parts": [
                {
                    "functionCall": {**function, "args": _SEARCH},
                    "thoughtSignature": owner,
                }
            ],
        },
        {"parts": [{"functionResponse": {**function, "response": _SEARCH}}]},
    ]
    config = {
        "functionCallingConfig": {
            "mode": "AUTO",
            "allowedFunctionNames": ["file_search"],
        }
    }
    for placeholder in (
        {},
        {"fileSearch": None, "file_search": _STORES},
        {"fileSearch": {}, "file_search": _STORES},
        {"file_search": True},
        {"fileSearch": [_STORES]},
        {"file_search": {"topK": 4}},
        {"file_search": {"metadata_filter": _FILTER}},
        {"fileSearch": {"unknown": _STORES}},
        {
            "fileSearch": {
                "fileSearchStoreNames": None,
                "file_search_store_names": [_STORE],
            }
        },
        {
            "fileSearch": {
                "fileSearchStoreNames": [],
                "file_search_store_names": [_STORE],
            }
        },
        {"fileSearch": {"fileSearchStoreNames": _STORE}},
        {"fileSearch": {"fileSearchStoreNames": [False, 3, {}, "", " \t\n", [_STORE]]}},
    ):
        body = {
            "contents": contents,
            "tools": [placeholder, {"googleSearch": {}}, _FUNCTIONS],
            "toolConfig": config,
        }
        response = await route.raw.post(_PATH + method, json=body)
        assert response.status_code == 200 and response.text.count("Blue.") == 1
        assert sent[-1] == sent[0]
    assert sent[0][TopLevelIndex.TOOLS] == [
        TOOLS_TEMPLATES["google_search"],
        [None, [["file_search"]]],
    ]
    assert sent[0][TopLevelIndex.CONTENTS][-2:] == [
        [
            [
                AistudioPart(
                    function_call=("file_search", _SEARCH, "A"), thought_signature=owner
                ).to_wire()
            ],
            "model",
        ],
        [
            [AistudioPart(function_response=("file_search", _SEARCH, "A")).to_wire()],
            "user",
        ],
    ]
    # NONE disables hosted and client tools alike; an allowlist only filters client functions.
    for mode in (" none ", 3):
        response = await route.raw.post(
            _PATH + method,
            json={
                "contents": contents,
                "tools": [_SEARCH, _FUNCTIONS, {"googleSearch": {}}],
                "tool_config": {
                    "function_calling_config": {
                        "mode": mode,
                        "allowed_function_names": ["file_search"],
                    }
                },
            },
        )
        assert response.status_code == 200 and response.text.count("Blue.") == 1
        assert sent[-1][TopLevelIndex.CONTENTS] == sent[0][TopLevelIndex.CONTENTS]
        wire = sent[-1]
        assert len(wire) <= TopLevelIndex.TOOLS or wire[TopLevelIndex.TOOLS] is None


@pytest.mark.parametrize("method", _METHODS)
async def test_existing_native_errors_win_even_after_a_store_is_found(
    route, sent, method
):
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    for extra, earlier in (
        ({"contents": []}, "contents is required"),
        (
            {"contents": [{"parts": [{"tool_call": {"args": {}}}]}]},
            "server-side tool history",
        ),
        ({"generationConfig": {"topK": []}}, "topK"),
        ({"cachedContent": "cachedContents/example"}, "cachedContent"),
        ({"generationConfig": {"candidateCount": 2}}, "candidateCount"),
        ({"generationConfig": {"maxOutputTokens": 0}}, "maxOutputTokens"),
        (
            # AUDIO/VIDEO 已是合法输出模态（TTS / Veo），这里用真正未知的模态
            {"generationConfig": {"responseModalities": ["HOLOGRAM"]}},
            "Unsupported response modalities",
        ),
        (
            {"generationConfig": {"responseJsonSchema": False}},
            "generationConfig.responseJsonSchema",
        ),
        (
            {"toolConfig": {"includeServerSideToolInvocations": True}},
            "includeServerSideToolInvocations",
        ),
        (
            {"tools": [_SEARCH, {"functionDeclarations": [{}]}]},
            "functionDeclarations[].name",
        ),
        (
            {"safetySettings": [{"category": "bad", "threshold": "bad"}]},
            "Unsupported safety category",
        ),
        (
            {
                "tools": [
                    _SEARCH,
                    {
                        "functionDeclarations": [
                            {"name": "f", "responseJsonSchema": False}
                        ]
                    },
                ]
            },
            "tools[1].functionDeclarations[0].responseJsonSchema",
        ),
    ):
        body = {"contents": _CONTENTS, "tools": [_SEARCH], **extra}
        response = await route.raw.post(
            f"/v1beta/models/gemini-4-neon:{method}", json=body
        )
        assert earlier in _error(response)["message"]
    assert not sent


async def test_counts_ignore_stores_without_weakening_the_named_declaration_guard(
    route, sent, monkeypatch
):
    count = AsyncMock(return_value=17)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    body = {"contents": _CONTENTS, "tools": [_SEARCH]}
    direct = await route.raw.post(_PATH + "countTokens", json=body)
    assert direct.json() == {"totalTokens": 17}
    for wrapper in ("generateContentRequest", "generate_content_request"):
        counted = await route.raw.post(_PATH + "countTokens", json={wrapper: body})
        assert counted.json() == direct.json()
        rejected = await route.raw.post(
            _PATH + "countTokens",
            json={wrapper: {**body, "tools": [_SEARCH, _FUNCTIONS]}},
        )
        assert (
            "generateContentRequest.tools.functionDeclarations"
            in _error(rejected)["message"]
        )
    assert count.await_count == 3 and not sent


def test_non_native_normalization_and_public_dumps_ignore_the_carrier():
    def normalized(tool):
        return normalize_gemini_request(
            GeminiGenerateContentRequest.model_validate(
                {"contents": _CONTENTS, "tools": [tool]}
            ),
            MODEL,
        )

    assert normalized(_SEARCH) == normalized({})
    tool = GeminiTool.model_validate(_SEARCH)
    assert tool.model_dump(exclude_none=True) == {}
    assert "private-fixture" not in repr(tool)
