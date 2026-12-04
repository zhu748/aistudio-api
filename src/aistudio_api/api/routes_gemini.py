"""Gemini-compatible API routes."""

from __future__ import annotations

import json
import re
from functools import partial
from typing import Annotated

from fastapi import APIRouter, Depends, HTTPException, Request
from fastapi.responses import JSONResponse
from pydantic import AfterValidator, ValidatorFunctionWrapHandler, WrapValidator

from aistudio_api.api.keepalive import keepalive_response
from aistudio_api.api.response_models import GeminiGenerateContentResponse
from aistudio_api.application.api_service_gemini import (
    handle_gemini_count_tokens,
    handle_gemini_generate_content,
    record_native_gemini_parts,
)
from aistudio_api.application.chat_service import validate_native_model_options
from aistudio_api.infrastructure.gateway.client import AIStudioClient
from aistudio_api.infrastructure.signature_trace import (
    get_signature_trace,
    set_trace_protocol,
)
from aistudio_api.infrastructure.utils.logger import get_logger

from .dependencies import get_client
from .request_resume import activate_resume
from .schemas import GeminiCountTokensRequest, GeminiGenerateContentRequest

logger = get_logger("routes.gemini")
router = APIRouter()

_TRUTHY = frozenset({"1", "true", "yes", "on", "y", "t"})
_FALSY = frozenset({"0", "false", "no", "off", "n", "f"})
# 日志注入防护（L6）：model_path 来自 URL，未过滤时控制字符可注入伪造日志行
_CONTROL_CHARS_RE = re.compile(r"[\x00-\x1f\x7f]+")
# @google/genai uses Node's process.version here, but sends gl-node/web in browsers.
_NODE_RUNTIME_RE = re.compile(r"gl-node/v[0-9]+\.[0-9]+\.[0-9]+(?:[-+].+)?")


_VIDEO_SETTINGS = ("startOffset", "start_offset", "endOffset", "end_offset", "fps")
_RESOLUTION_SETTINGS = ("level", "numTokens", "num_tokens")
_PART_MEDIA_SETTINGS = (
    ("videoMetadata", _VIDEO_SETTINGS),
    ("video_metadata", _VIDEO_SETTINGS),
    ("mediaResolution", _RESOLUTION_SETTINGS),
    ("media_resolution", _RESOLUTION_SETTINGS),
)
_SERVER_TOOL_FIELDS = (
    ("toolCall", "tool_call", "args"),
    ("toolResponse", "tool_response", "response"),
)
_PART_CHECK_FIELDS = frozenset(name for name, _ in _PART_MEDIA_SETTINGS).union(
    key for camel, snake, _ in _SERVER_TOOL_FIELDS for key in (camel, snake)
)


def _server_tool_field(part: dict[str, object]) -> str | None:
    # All three SDK members are optional. A present {} payload is meaningful,
    # but an empty/unknown record or a wrong-typed placeholder isn't a replay.
    for camel, snake, payload_field in _SERVER_TOOL_FIELDS:
        key = camel if camel in part else snake
        record = part.get(key)
        if (
            not isinstance(record, dict)
            or not record
            or not record.keys() <= {"id", "toolType", "tool_type", payload_field}
        ):
            continue
        record_id = record.get("id")
        tool_type = record.get("toolType", record.get("tool_type"))
        payload = record.get(payload_field)
        if (
            (record_id is not None and not isinstance(record_id, str))
            or (tool_type is not None and not isinstance(tool_type, str))
            or (payload is not None and not isinstance(payload, dict))
        ):
            continue
        if (
            payload is not None
            or (record_id and record_id.strip())
            or (
                tool_type
                and tool_type.strip().upper() not in ("", "TOOL_TYPE_UNSPECIFIED")
            )
        ):
            return key
    return None


def _check_content_parts(
    content: object, path: str, turn: int | None = None, server_tool: str | None = None
) -> str | None:
    if not isinstance(content, dict) or not isinstance(
        parts := content.get("parts"), list
    ):
        return server_tool
    for index, part in enumerate(parts):
        if not isinstance(part, dict) or part.keys().isdisjoint(_PART_CHECK_FIELDS):
            continue
        for name, fields in _PART_MEDIA_SETTINGS:
            options = part.get(name)
            if not isinstance(options, dict):
                continue
            for field in fields:
                value = options.get(field)
                if isinstance(value, str):
                    value = value.strip()
                    if not value:
                        continue
                elif isinstance(value, bool) or not isinstance(value, (int, float)):
                    continue
                if field == "level" and value in (
                    0,
                    "0",
                    "MEDIA_RESOLUTION_UNSPECIFIED",
                ):
                    continue
                # Report only the field path, never the Part's media or user data.
                location = path if turn is None else f"{path}[{turn}]"
                raise HTTPException(
                    400,
                    detail=f"{location}.parts[{index}].{name}.{field} is not supported on a Gemini Part",
                )
        # History is defined on contents, not the system instruction. Continue
        # checking media on later Parts so existing validation keeps priority.
        if (
            turn is not None
            and server_tool is None
            and (key := _server_tool_field(part))
        ):
            server_tool = f"{path}[{turn}].parts[{index}].{key}"
    return server_tool


def _validate_native_body(
    body: object, validate: ValidatorFunctionWrapHandler, *, count: bool = False
) -> object:
    """Check unsupported native fields at their protocol-defined locations."""
    if not isinstance(body, dict):
        return validate(body)
    contents = body.get("contents")
    contents_path = "contents"
    generation = body
    prefix = ""
    wrapper = None
    if count:
        # Count consumes top-level contents if present, otherwise the wrapped
        # contents, plus the wrapped system instruction in either case.
        wrapper = (
            "generateContentRequest"
            if "generateContentRequest" in body
            else "generate_content_request"
        )
        generation = body.get(wrapper)
        prefix = f"{wrapper}."
        if not contents and isinstance(generation, dict):
            contents = generation.get("contents")
            contents_path = prefix + "contents"
    server_tool = None
    if isinstance(contents, list):
        for i, content in enumerate(contents):
            server_tool = _check_content_parts(content, contents_path, i, server_tool)
    if isinstance(generation, dict):
        key = (
            "systemInstruction"
            if "systemInstruction" in generation
            else "system_instruction"
        )
        _check_content_parts(generation.get(key), prefix + key)
        key = "cachedContent" if "cachedContent" in generation else "cached_content"
        ref = generation.get(key)
        if isinstance(ref, str) and ref.strip():
            # Preserve existing body/schema errors without exposing a resource
            # name when Pydantic includes the enclosing input in such an error.
            inline = {
                k: v
                for k, v in generation.items()
                if k not in ("cachedContent", "cached_content")
            }
            validate({**body, wrapper: inline} if wrapper else inline)
            raise HTTPException(
                400,
                f"{prefix}{key} is not supported: the proxy cannot load stored "
                "prompt context. Send the history in contents and any system instruction in "
                "systemInstruction inline instead",
            )
    req = validate(body)
    if server_tool is not None:
        if isinstance(req, GeminiGenerateContentRequest):
            # The outer candidate validator doesn't run if this wrapper raises.
            _check_native_candidate_count(req)
        raise HTTPException(
            400, f"{server_tool}: server-side tool history is not supported"
        )
    return req


def _check_native_response_schema(
    req: GeminiGenerateContentRequest,
) -> GeminiGenerateContentRequest:
    # Count ignores generation settings. Only generation needs to reject an
    # unrepresentable JSON Schema, and only when no primary wire schema wins.
    config = req.generationConfig
    if (
        config is not None
        and config.responseSchema is None
        and isinstance(config.responseJsonSchema, (dict, bool))
    ):
        raise HTTPException(
            400,
            "generationConfig.responseJsonSchema is not supported; "
            "use responseSchema for a Gemini Schema",
        )
    return req


def _check_native_candidate_count(
    req: GeminiGenerateContentRequest,
) -> GeminiGenerateContentRequest:
    config = req.generationConfig
    count = config.candidateCount if config is not None else None
    if type(count) is int and count > 1:
        raise HTTPException(
            400, "generationConfig.candidateCount: this proxy supports only 1 candidate"
        )
    return req


_NativeGenerate = Annotated[
    GeminiGenerateContentRequest,
    AfterValidator(_check_native_response_schema),
    WrapValidator(_validate_native_body),
    # Outside the wrapper so earlier media, schema and cached-content errors win.
    AfterValidator(_check_native_candidate_count),
]
_NativeCount = Annotated[
    GeminiCountTokensRequest, WrapValidator(partial(_validate_native_body, count=True))
]


def _sanitize_model_path(model_path: str) -> str:
    """清洗路径参数中的控制字符，避免日志伪造（CRLF 注入）。"""
    return _CONTROL_CHARS_RE.sub("", model_path)


def _validate_generation_model(
    model_path: str, req: GeminiGenerateContentRequest
) -> str:
    model = _sanitize_model_path(model_path)
    try:
        validate_native_model_options(req, model)
    except ValueError as exc:
        raise HTTPException(400, str(exc)) from exc
    tool_config = req.toolConfig
    if (
        tool_config is not None
        and tool_config.get(
            "includeServerSideToolInvocations",
            tool_config.get("include_server_side_tool_invocations"),
        )
        is True
    ):
        raise HTTPException(
            400,
            "toolConfig.includeServerSideToolInvocations: "
            "this proxy cannot return server-side tool calls or results",
        )
    return model


def _parse_anti_truncation_header(request: Request) -> bool | None:
    """解析 ``X-Anti-Truncation`` 请求头：真值强制开启，假值强制关闭，
    缺省或无法识别时返回 None（跟随 config.yaml 全局配置）。"""
    value = request.headers.get("x-anti-truncation")
    if value is None:
        return None
    normalized = value.strip().lower()
    if normalized in _TRUTHY:
        return True
    if normalized in _FALSY:
        return False
    return None


def _needs_sdk_terminal_part(request: Request) -> bool:
    # The Python and JavaScript GenAI chat SDKs drop a turn with an empty final
    # candidate. Require both SDK and runtime labels in the same header.
    for name in ("x-goog-api-client", "user-agent"):
        labels = request.headers.get(name, "").lower().split()
        if any(label.startswith("google-genai-sdk/") for label in labels) and any(
            label.startswith("gl-python/")
            or _NODE_RUNTIME_RE.fullmatch(label)
            or label == "gl-node/web"
            for label in labels
        ):
            return True
    return False


_LARGE_INLINE_CHARS = 256 * 1024
_MAX_IMAGE_JSON_PARTS = 32
_IMAGE_PART_KEYS = frozenset({"text", "thought", "thoughtSignature", "inlineData"})


class _MixedImageJSONResponse(JSONResponse):
    # Match JSONResponse.render exactly, but don't widen a whole base64 image
    # to the Unicode width of its caption before encoding it back to UTF-8.
    _encoder = json.JSONEncoder(
        ensure_ascii=False, allow_nan=False, separators=(",", ":")
    )

    def render(self, content: object) -> bytes:
        try:
            return b"".join(
                s.encode("utf-8") for s in self._encoder.iterencode(content)
            )
        except UnicodeEncodeError:
            # A lone surrogate is invalid. Report its original whole-body
            # offset, not an offset relative to the failing JSON fragment.
            pass
        return super().render(content)


def _native_unary_json(response: GeminiGenerateContentResponse) -> JSONResponse:
    # An absent field and a present empty-text signature carrier are different
    # Parts. Both paths serialize the exact same sparse, typed response.
    body = response.model_dump(mode="json", exclude_none=True)
    candidates = body["candidates"]
    if len(candidates) == 1:
        parts = candidates[0]["content"]["parts"]
        if (
            len(parts) <= _MAX_IMAGE_JSON_PARTS
            and any(
                (blob := p.get("inlineData")) is not None
                and len(blob["data"]) >= _LARGE_INLINE_CHARS
                for p in parts
            )
            and any((text := p.get("text")) and not text.isascii() for p in parts)
            # Arbitrary nested tool/code payloads can have unbounded numbers
            # of fragments. Only the small, flat image/text shape uses join.
            and all(
                p.keys() <= _IMAGE_PART_KEYS
                and (
                    (blob := p.get("inlineData")) is None
                    or (
                        blob["mimeType"].startswith("image/") and blob["data"].isascii()
                    )
                )
                for p in parts
            )
        ):
            return _MixedImageJSONResponse(body)
    return JSONResponse(body)


@router.post(
    "/v1beta/{model_path:path}:generateContent",
    response_model=GeminiGenerateContentResponse,
)
async def generate_content(
    model_path: str,
    req: _NativeGenerate,
    http_request: Request,
    client: AIStudioClient = Depends(get_client),
):
    clean_model = _validate_generation_model(model_path, req)
    if req.contents:
        activate_resume(http_request)
    set_trace_protocol("gemini")
    logger.debug("收到 generateContent 请求: model=%s", clean_model)

    async def respond():
        response = await handle_gemini_generate_content(
            clean_model,
            req,
            client,
            stream=False,
            anti_truncation=_parse_anti_truncation_header(http_request),
            native_schema=True,
            migrate_history=True,
        )
        assert isinstance(response, GeminiGenerateContentResponse)
        if response.candidates and response.candidates[0].content:
            record_native_gemini_parts(response.candidates[0].content.parts)
        if (trace := get_signature_trace()) is not None:
            trace.emit_inbound_log()
        return _native_unary_json(response)

    return await keepalive_response(respond, http_request)


@router.post("/v1beta/{model_path:path}:countTokens")
async def count_tokens(
    model_path: str,
    req: _NativeCount,
    client: AIStudioClient = Depends(get_client),
):
    """Gemini 协议 ``models.countTokens``：转发到上游真实 CountTokens 端点。

    2026-11 HAR 实测：上游该端点无需 WAA snapshot，响应首位即
    AI Studio 界面展示的 token 总数（含 1 个固定开销 token）。
    """
    clean_model = _sanitize_model_path(model_path)
    logger.debug("收到 countTokens 请求: model=%s", clean_model)
    return await handle_gemini_count_tokens(clean_model, req, client)


@router.post("/v1beta/{model_path:path}:streamGenerateContent")
async def stream_generate_content(
    model_path: str,
    req: _NativeGenerate,
    http_request: Request,
    client: AIStudioClient = Depends(get_client),
):
    clean_model = _validate_generation_model(model_path, req)
    if req.contents:
        activate_resume(http_request)
    set_trace_protocol("gemini")
    logger.debug("收到 streamGenerateContent 请求: model=%s", clean_model)
    return await handle_gemini_generate_content(
        clean_model,
        req,
        client,
        stream=True,
        anti_truncation=_parse_anti_truncation_header(http_request),
        sdk_terminal=_needs_sdk_terminal_part(http_request),
        native_schema=True,
        migrate_history=True,
        mark_native_terminal=getattr(http_request.state, "mark_native_terminal", None),
    )
