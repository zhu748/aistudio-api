"""OpenAI / Anthropic(Claude) 兼容层路由。

- ``POST /v1/chat/completions`` — OpenAI Chat Completions（流式 / 非流式）
- ``POST /v1/responses`` — OpenAI Responses API（流式 / 非流式）
- ``POST /v1/messages`` — Claude Messages API（流式 / 非流式）
- ``POST /v1/messages/count_tokens`` — Claude token 数估算
- ``GET /v1/models`` — 模型列表（按 ``anthropic-version`` 请求头自动区分
  OpenAI / Claude 响应格式）
- ``GET /v1/models/{model_id}`` — 模型详情（同上双格式）

鉴权复用 ``require_api_key``：同时接受 ``Authorization: Bearer``（OpenAI）、
``x-api-key``（Claude）与 ``x-goog-api-key`` / ``?key=``（Gemini）。
"""

from __future__ import annotations

import json
import re
from collections.abc import Iterable
from itertools import chain
from typing import TYPE_CHECKING

from fastapi import APIRouter, Depends, HTTPException, Request
from fastapi.responses import JSONResponse, StreamingResponse

from aistudio_api.api.dependencies import get_client, get_runtime_state
from aistudio_api.api.keepalive import (
    STREAM_HEADERS,
    HeartbeatStreamingResponse,
    keepalive_response,
)
from aistudio_api.api.request_resume import activate_resume, reject_resume
from aistudio_api.api.response_models import GeminiGenerateContentResponse
from aistudio_api.api.schemas_compat import (
    ClaudeMessagesCreateRequest,
    ClaudeMessagesRequest,
    OpenAIChatCompletionRequest,
    OpenAIResponsesRequest,
)
from aistudio_api.application._unary_chat_prefix import UnaryChatPrefix
from aistudio_api.application.api_service_gemini import (
    GeminiStreamResponse,
    handle_gemini_generate_content,
)
from aistudio_api.application.compat_openai import _normalized_stop_sequences
from aistudio_api.application.compat_service import (
    _openai_reasoning_effort,
    build_claude_message,
    build_openai_completion,
    claude_stream_adapter,
    claude_to_gemini_request,
    is_claude_compat_request,
    openai_stream_adapter,
    openai_to_gemini_request,
)
from aistudio_api.application.compat_shared import _DATA_URL_RE
from aistudio_api.application.responses_delivery import (
    ResponsesFailure,
    ResponsesStreamDelivery,
)
from aistudio_api.application.responses_service import (
    ResponsesToolMetadata,
    build_responses_object,
    build_responses_preparation_failure,
    copy_responses_metadata,
    preflight_responses_input,
    responses_instruction_receipt,
    responses_stream_adapter,
    responses_to_gemini_request,
)
from aistudio_api.infrastructure.gateway.client import AIStudioClient
from aistudio_api.infrastructure.request_context import (
    current_request,
    record_requested_parameters,
)
from aistudio_api.infrastructure.utils.logger import get_logger

from .routes_gemini import _parse_anti_truncation_header

if TYPE_CHECKING:
    from aistudio_api.api.state import RuntimeState

logger = get_logger("routes.compat")
router = APIRouter()

_STREAM_HEADERS = STREAM_HEADERS


def _truthy(value: object) -> bool:
    """宽松布尔解析：兼容部分客户端把布尔写成字符串 'true'/'1' 的情况。"""
    if isinstance(value, bool):
        return value
    if isinstance(value, str):
        return value.strip().lower() in ("1", "true", "yes", "on", "y", "t")
    return False


_MEDIA_BASE64 = re.compile(r"[A-Za-z0-9+/]++={0,2}")


def _shrink_media_block(block: object) -> object:
    """Project just the encoded value of an inline Claude image or PDF block."""
    if not isinstance(block, dict) or block.get("type") not in ("image", "document"):
        return block
    source = block.get("source")
    if not isinstance(source, dict) or source.get("type") not in ("base64", "url"):
        return block
    key = "data" if source["type"] == "base64" else "url"
    value = source.get(key)
    if not isinstance(value, str) or len(value) <= 256:
        return block

    image = block["type"] == "image"
    mime = source.get("media_type", "image/png" if image else "application/pdf")
    encoded, start = value, 0
    if key == "url":
        # Use the converter's URL syntax, but never fetch, decode or charge media here.
        encoded = value.strip()
        match = _DATA_URL_RE.fullmatch(encoded)
        if match is None:
            return block
        mime, start = match["mime"], match.start("data")
    if not isinstance(mime, str) or not (
        mime.lower().startswith("image/")
        if image
        else mime.lower() == "application/pdf"
    ):
        return block
    if _MEDIA_BASE64.fullmatch(encoded, start) is None:
        return block
    return {**block, "source": {**source, key: f"<base64 media: {len(value)} chars>"}}


def _shrink_media_payloads(content: object) -> object:
    """Visit only message content blocks and a tool result's immediate content blocks."""
    if not isinstance(content, list):
        return content
    projected: list[object] = []
    for block in content:
        if (
            isinstance(block, dict)
            and block.get("type") == "tool_result"
            and isinstance(items := block.get("content"), list)
        ):
            projected.append(
                {**block, "content": [_shrink_media_block(i) for i in items]}
            )
        else:
            projected.append(_shrink_media_block(block))
    return projected


_CJK_CHAR_CLASS = "[\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uf900-\ufaff]"
# 显式写出首字符以保留 re 的字符集查找快路径；随后一次替换整段 CJK，而非逐字替换。
_CJK_RUN_RE = re.compile(_CJK_CHAR_CLASS + _CJK_CHAR_CLASS + "*+")
_ESTIMATE_CHUNK_CHARS = 32_768
_LONG_COUNT_TURN_CHARS = 8_192
_MIN_SPLIT_HISTORY_CHARS = 32_768
# ASCII 折算除数（按 Claude Code 真实流量对照 Gemini promptTokenCount 校准，见 _estimate_tokens）
_ASCII_CHARS_PER_TOKEN = 3.5


def _count_ascii_and_cjk(text: str) -> tuple[int, int]:
    ascii_chars = len(text.encode("ascii", errors="ignore"))
    cjk_chars = len(text) - len(_CJK_RUN_RE.sub("", text))
    return ascii_chars, cjk_chars


def _estimate_tokens(text: str) -> int:
    """按字符类别加权估算 token 数（不依赖外部 tokenizer）。

    经验折算（与主流 BPE 分词器偏差在 ±20% 内）：
    - ASCII：约 3.5 字符 / token
    - CJK（含日文假名、韩文）：约 1 字符 / token
    - 其它非 ASCII（emoji、带变音符的拉丁字母等）：约 1.5 字符 / token

    旧实现统一用 ``len(text) // 4``，对中文低估 4 倍以上。
    ASCII 除数由 4.0 校准为 3.5：Claude Code 流量以代码/JSON 为主，
    两份真实抓包（357KB 客户端体、1.49MB 上游线缆体）对照 Gemini 返回的
    promptTokenCount，4.0 分别低估 16% / 11%，3.5 时偏差在 ±2% 内。
    计数全部下沉到 C 层（P6）：逐字符 Python 循环在数 MB 文本上会
    占满 CPU 数秒——纯 ASCII 直接取长度，混合文本用 encode-ignore 计数
    ASCII，用正则整段移除 CJK 后的长度差计数 CJK。长混合文本按字符分块，
    限制替换过程中暂存的非 CJK 片段；只累加字符数，最后统一折算。
    """
    return _weighted_tokens(*_token_char_counts(text))


def _token_char_counts(text: str) -> tuple[int, int, int]:
    """Count ASCII, CJK and other characters without unbounded regex temporaries."""
    total = len(text)
    if text.isascii():
        return total, 0, 0
    # 请求序列化总是内建 str；直接传入的 str 子类保持原有的不切片语义。
    if total <= _ESTIMATE_CHUNK_CHARS or type(text) is not str:
        ascii_chars, cjk_chars = _count_ascii_and_cjk(text)
    else:
        ascii_chars = cjk_chars = 0
        for start in range(0, total, _ESTIMATE_CHUNK_CHARS):
            chunk = text[start : start + _ESTIMATE_CHUNK_CHARS]
            if chunk.isascii():
                ascii_chars += len(chunk)
            else:
                chunk_ascii, chunk_cjk = _count_ascii_and_cjk(chunk)
                ascii_chars += chunk_ascii
                cjk_chars += chunk_cjk
    return ascii_chars, cjk_chars, max(0, (total - ascii_chars) - cjk_chars)


def _weighted_tokens(ascii_chars: int, cjk_chars: int, other_chars: int) -> int:
    weighted = ascii_chars / _ASCII_CHARS_PER_TOKEN + cjk_chars + other_chars / 1.5
    return int(weighted + 0.5)


@router.post("/v1/chat/completions")
async def openai_chat_completions(
    req: OpenAIChatCompletionRequest,
    http_request: Request,
    client: AIStudioClient = Depends(get_client),
):
    """OpenAI Chat Completions 兼容端点。"""
    if req.messages and req.n in (None, 1):
        activate_resume(http_request)
    # 思考强度统一归一化后记录（优先），同时保留客户端原始形态便于面板排查
    record_requested_parameters(
        {
            "reasoning_effort": _openai_reasoning_effort(req) or req.reasoning_effort,
            "reasoning": req.reasoning,
            "thinking": req.thinking,
            "enable_thinking": req.enable_thinking,
            "temperature": req.temperature,
            "top_p": req.top_p,
            "max_tokens": req.max_tokens,
            "max_completion_tokens": req.max_completion_tokens,
        }
    )
    observation = current_request.get()
    if observation is not None:
        observation.requested_model = req.model
        observation.is_stream = req.stream

    async def respond():
        try:
            gemini_req, resolved_model = await openai_to_gemini_request(req)
        except ValueError as exc:
            reject_resume(http_request)
            raise HTTPException(
                400, detail={"message": str(exc), "type": "bad_request"}
            ) from exc

        include_usage = False
        if isinstance(req.stream_options, dict):
            include_usage = _truthy(req.stream_options.get("include_usage"))
        # 响应侧停止词防御需要原始 stop（上游不执行 stopSequences 时截断）
        stop_sequences = _normalized_stop_sequences(req.stop)

        # Empty transformed history is rejected by Gemini normalization.
        # Let that unchanged error formatter send the original POST response.
        if not gemini_req.contents:
            reject_resume(http_request)

        logger.info(
            "OpenAI 兼容请求: model=%s → %s, stream=%s, 轮数=%d",
            req.model,
            resolved_model,
            req.stream,
            len(req.messages),
        )

        prefix = None if req.stream else UnaryChatPrefix()
        response = await handle_gemini_generate_content(
            resolved_model,
            gemini_req,
            client,
            stream=req.stream,
            anti_truncation=_parse_anti_truncation_header(http_request),
            unary_chat_prefix=prefix,
        )
        if req.stream:
            if isinstance(response, StreamingResponse):
                return HeartbeatStreamingResponse(
                    openai_stream_adapter(
                        response.frames
                        if isinstance(response, GeminiStreamResponse)
                        else response.body_iterator,
                        requested_model=req.model,
                        include_usage=include_usage,
                        stop_sequences=stop_sequences,
                        register_failure=lambda handler: setattr(
                            http_request.state, "stream_failure", handler
                        ),
                    ),
                    media_type="text/event-stream",
                    headers=_STREAM_HEADERS,
                )
        elif isinstance(response, GeminiGenerateContentResponse):
            return JSONResponse(
                content=build_openai_completion(
                    response,
                    requested_model=req.model,
                    stop_sequences=stop_sequences,
                    verified_prefix=prefix.owners if prefix is not None else (),
                )
            )
        raise HTTPException(
            500,
            detail={
                "message": "Unexpected upstream response type",
                "type": "server_error",
            },
        )

    return await keepalive_response(respond, http_request, stream=req.stream)


@router.post("/v1/responses")
async def openai_responses(
    req: OpenAIResponsesRequest,
    http_request: Request,
    client: AIStudioClient = Depends(get_client),
):
    """OpenAI Responses API 兼容端点（openai-python / Codex CLI 等）。"""
    record_requested_parameters(
        {
            "reasoning": req.reasoning,
            "temperature": req.temperature,
            "top_p": req.top_p,
            "max_output_tokens": req.max_output_tokens,
        }
    )
    observation = current_request.get()
    if observation is not None:
        observation.requested_model = req.model
        observation.is_stream = req.stream

    unsupported_mode = req.background is True or req._literal_store_true
    if unsupported_mode:
        # Neither jobs nor stored responses can be retrieved. Preserve earlier
        # input errors, but never commit inline keepalives for these requests.
        try:
            preflight_responses_input(req)
        except ValueError as exc:
            raise HTTPException(
                400, detail={"message": str(exc), "type": "bad_request"}
            ) from exc

    if not unsupported_mode and not req.previous_response_id:
        activate_resume(http_request)

    def register_failure(handler: ResponsesFailure) -> None:
        http_request.state.stream_failure = handler

    delivery = None
    if req.stream and hasattr(http_request.state, "responses_accept_event"):
        delivery = ResponsesStreamDelivery()
        http_request.state.responses_accept_event = delivery.accept

    # The pre-conversion error callback needs only these fields, never input
    # history or attachments. Release the raw tool fields once converted.
    model = req.model
    metadata = copy_responses_metadata(req.metadata)
    instruction_receipt = responses_instruction_receipt(req)
    # A receipt describes this request, not the effective generation limit or usage.
    cap = req.max_output_tokens
    max_output_tokens_receipt = (
        cap
        if "max_output_tokens" in req.model_fields_set and cap is not None and cap > 0
        else None
    )
    unprepared_tools = req.tools, req.tool_choice
    tool_metadata: ResponsesToolMetadata | None = None

    def preparation_error(code: int, message: str) -> list[str]:
        return build_responses_preparation_failure(
            model,
            code,
            message,
            register_failure=register_failure,
            delivery=delivery,
            tool_metadata=tool_metadata
            or ResponsesToolMetadata.before_conversion(*unprepared_tools),
            metadata=metadata,
            instruction_receipt=instruction_receipt,
            max_output_tokens_receipt=max_output_tokens_receipt,
        )

    async def respond():
        nonlocal tool_metadata, unprepared_tools
        try:
            gemini_req, resolved_model = await responses_to_gemini_request(req)
        except ValueError as exc:
            reject_resume(http_request)
            raise HTTPException(
                400, detail={"message": str(exc), "type": "bad_request"}
            ) from exc

        tool_metadata = ResponsesToolMetadata.from_gemini(
            gemini_req.tools, gemini_req.toolConfig
        )
        unprepared_tools = (None, None)
        input_desc = "string" if isinstance(req.input, str) else "items"
        logger.info(
            "Responses 兼容请求: model=%s → %s, stream=%s, input=%s",
            req.model,
            resolved_model,
            req.stream,
            input_desc,
        )

        response = await handle_gemini_generate_content(
            resolved_model,
            gemini_req,
            client,
            stream=req.stream,
            anti_truncation=_parse_anti_truncation_header(http_request),
        )
        include_encrypted_reasoning = bool(
            req.include and "reasoning.encrypted_content" in req.include
        )
        if req.stream:
            if isinstance(response, StreamingResponse):
                return HeartbeatStreamingResponse(
                    responses_stream_adapter(
                        response.frames
                        if isinstance(response, GeminiStreamResponse)
                        else response.body_iterator,
                        requested_model=req.model,
                        register_failure=register_failure,
                        delivery=delivery,
                        include_encrypted_reasoning=include_encrypted_reasoning,
                        tool_metadata=tool_metadata,
                        metadata=metadata,
                        instruction_receipt=instruction_receipt,
                        max_output_tokens_receipt=max_output_tokens_receipt,
                    ),
                    media_type="text/event-stream",
                    headers=_STREAM_HEADERS,
                )
        elif isinstance(response, GeminiGenerateContentResponse):
            return JSONResponse(
                content=build_responses_object(
                    response,
                    requested_model=req.model,
                    include_encrypted_reasoning=include_encrypted_reasoning,
                    tool_metadata=tool_metadata,
                    metadata=metadata,
                    instruction_receipt=instruction_receipt,
                    max_output_tokens_receipt=max_output_tokens_receipt,
                )
            )
        raise HTTPException(
            500,
            detail={
                "message": "Unexpected upstream response type",
                "type": "server_error",
            },
        )

    return await keepalive_response(
        respond,
        http_request,
        stream=req.stream,
        preparation_error=preparation_error,
    )


@router.post("/v1/messages")
async def claude_messages(
    req: ClaudeMessagesCreateRequest,
    http_request: Request,
    client: AIStudioClient = Depends(get_client),
):
    """Anthropic Claude Messages 兼容端点。"""
    record_requested_parameters(
        {
            "thinking": req.thinking,
            # Claude effort 协议：Claude Code Max 档的思考强度在
            # output_config.effort，记录进请求详情便于核对映射结果。
            "output_config": req.output_config,
            "temperature": req.temperature,
            "top_p": req.top_p,
            "top_k": req.top_k,
            "max_tokens": req.max_tokens,
        }
    )
    observation = current_request.get()
    if observation is not None:
        observation.requested_model = req.model
        observation.is_stream = req.stream

    thread = req.thread
    if isinstance(thread, dict) and (
        thread.get("type") == "create"
        or (
            thread.get("type") == "continue"
            and isinstance(previous := thread.get("previous_message_id"), str)
            and previous.strip()
        )
    ):
        # The SDK will retry with its full local history only for this HTTP
        # error. Negotiate before keepalives commit 200 or preparation starts.
        return JSONResponse(
            status_code=400,
            content={
                "type": "error",
                "error": {
                    "type": "invalid_request_error",
                    "message": "Message threads are not supported. Send the full conversation without 'thread'.",
                    "details": {
                        "error_code": "thread_unsupported_request",
                        "unsupported": ["thread"],
                    },
                },
            },
        )

    if req.messages:
        activate_resume(http_request)

    async def respond():
        try:
            gemini_req, resolved_model = await claude_to_gemini_request(req)
        except ValueError as exc:
            reject_resume(http_request)
            raise HTTPException(
                400, detail={"message": str(exc), "type": "bad_request"}
            ) from exc

        # Empty transformed history is rejected by Gemini normalization.
        # Let that unchanged error formatter send the original POST response.
        if not gemini_req.contents:
            reject_resume(http_request)

        logger.info(
            "Claude 兼容请求: model=%s → %s, stream=%s, 轮数=%d",
            req.model,
            resolved_model,
            req.stream,
            len(req.messages),
        )

        response = await handle_gemini_generate_content(
            resolved_model,
            gemini_req,
            client,
            stream=req.stream,
            anti_truncation=_parse_anti_truncation_header(http_request),
            include_start_usage=req.stream,
        )
        if req.stream:
            if isinstance(response, StreamingResponse):
                return HeartbeatStreamingResponse(
                    claude_stream_adapter(
                        response.frames
                        if isinstance(response, GeminiStreamResponse)
                        else response.body_iterator,
                        requested_model=req.model,
                        stop_sequences=req.stop_sequences,
                        register_failure=lambda handler: setattr(
                            http_request.state, "stream_failure", handler
                        ),
                    ),
                    media_type="text/event-stream",
                    headers=_STREAM_HEADERS,
                )
        elif isinstance(response, GeminiGenerateContentResponse):
            return JSONResponse(
                content=build_claude_message(
                    response,
                    requested_model=req.model,
                    stop_sequences=req.stop_sequences,
                    output_config=req.output_config,
                )
            )
        raise HTTPException(
            500,
            detail={
                "message": "Unexpected upstream response type",
                "type": "server_error",
            },
        )

    return await keepalive_response(respond, http_request, stream=req.stream)


def _estimate_claude_input(req: ClaudeMessagesRequest) -> int:
    try:
        system, tools = req.system, req.tools
        messages: list[dict[str, object]] = []
        long_turns = long_chars = 0
        result_turns = result_chars = 0
        has_non_ascii_result = False
        for msg in req.messages:
            role, content = msg.role, _shrink_media_payloads(msg.content)
            messages.append({"role": role, "content": content})
            if (
                type(content) is str
                and (size := len(content)) >= _LONG_COUNT_TURN_CHARS
            ):
                long_turns += 1
                long_chars += size
            elif (
                type(content) is list
                and len(content) == 1
                and type(role) is str
                and role == "user"
                and type(block := content[0]) is dict
                and len(block) == 3  # Only the three required fields below.
                and type(kind := block.get("type")) is str
                and kind == "tool_result"
                and type(text := block.get("content")) is str
                and (size := len(text)) >= _LONG_COUNT_TURN_CHARS
                and type(tool_id := block.get("tool_use_id")) is str
                and tool_id
                and not tool_id.isspace()
            ):
                result_turns += 1
                result_chars += size
                has_non_ascii_result = has_non_ascii_result or not text.isascii()
    except (TypeError, ValueError):
        return _estimate_tokens(str(req.messages))

    # A non-ASCII result can widen the whole JSON string. ASCII-only results
    # keep the encoder's single pass unless plain text already earned a split.
    if has_non_ascii_result:
        long_turns += result_turns
        long_chars += result_chars
    if long_turns >= 2 and long_chars >= max(
        _MIN_SPLIT_HISTORY_CHARS, len(messages) * _LONG_COUNT_TURN_CHARS
    ):
        parts: Iterable[object] = chain((system, tools), messages)
        # All syntax outside these values is ASCII under json.dumps' defaults.
        ascii_chars = len('{"system": , "tools": , "messages": []}') + 2 * (
            len(messages) - 1
        )
    else:
        parts = ({"system": system, "tools": tools, "messages": messages},)
        ascii_chars = 0

    cjk_chars = other_chars = 0
    for part in parts:
        try:
            serialized = json.dumps(part, ensure_ascii=False, default=str)
        except (TypeError, ValueError):
            # Match the whole-payload fallback, discarding any earlier counts.
            return _estimate_tokens(str(req.messages))
        ascii_part, cjk_part, other_part = _token_char_counts(serialized)
        del serialized  # Don't hold this turn while encoding the next one.
        ascii_chars += ascii_part
        cjk_chars += cjk_part
        other_chars += other_part
    return _weighted_tokens(ascii_chars, cjk_chars, other_chars)


@router.post("/v1/messages/count_tokens")
async def claude_count_tokens(req: ClaudeMessagesRequest):
    """Claude token 计数端点：按字符类别加权估算。

    早先实现是 ``len(json.dumps(payload)) // 4``，对中文会低估约 4~6 倍
    （Claude Code 用本端点预判上下文余量，低估会导致实际请求超限）。
    改为显式分类计数：ASCII 约 4 字符/token，CJK 等宽字符约 1 字符/token，
    其它非 ASCII 按 1.5 字符/token 折算，比转义长度启发式更贴近 BPE 实际。
    """
    return JSONResponse(content={"input_tokens": max(1, _estimate_claude_input(req))})


@router.get("/v1/models")
async def list_models_compat(
    http_request: Request,
    runtime_state: RuntimeState = Depends(get_runtime_state),
):
    """模型列表：OpenAI / Claude 双格式（按 anthropic-version 头自动识别）。"""
    from aistudio_api.infrastructure.gateway.model_discovery import model_discovery

    session = runtime_state.client.session if runtime_state.client else None
    discovered = await model_discovery.get_models(session=session)

    from .routes_models import _iter_listed_variants, _to_gemini_model

    gemini_models = chain(
        map(_to_gemini_model, discovered), _iter_listed_variants(discovered)
    )

    if is_claude_compat_request(http_request):
        data = [
            {
                "type": "model",
                "id": model.name.removeprefix("models/"),
                "display_name": model.displayName or model.name,
                "created_at": "2025-01-01T00:00:00Z",
            }
            for model in gemini_models
        ]
        first_id = data[0]["id"] if data else None
        last_id = data[-1]["id"] if data else None
        return JSONResponse(
            content={
                "data": data,
                "first_id": first_id,
                "has_more": False,
                "last_id": last_id,
            }
        )

    data = [
        {
            "id": model.name.removeprefix("models/"),
            "object": "model",
            "created": 1735689600,
            "owned_by": "google",
        }
        for model in gemini_models
    ]
    return JSONResponse(content={"object": "list", "data": data})


@router.get("/v1/models/{model_id:path}")
async def get_model_compat(
    model_id: str,
    http_request: Request,
    runtime_state: RuntimeState = Depends(get_runtime_state),
):
    """模型详情：OpenAI / Claude 双格式。"""
    from aistudio_api.infrastructure.gateway.model_discovery import model_discovery

    from .routes_models import _iter_listed_variants, _to_gemini_model

    session = runtime_state.client.session if runtime_state.client else None
    discovered = await model_discovery.get_models(session=session)
    model_info = model_discovery.find_model_by_id(model_id, discovered)
    if model_info is not None:
        model = _to_gemini_model(model_info)
    else:
        # Discovery IDs, aliases and fallbacks take precedence over synthetic IDs.
        model = next(
            _iter_listed_variants(
                discovered, requested_id=model_id.removeprefix("models/")
            ),
            None,
        )
    if model is None:
        raise HTTPException(
            status_code=404,
            detail={"message": f"model '{model_id}' not found", "type": "not_found"},
        )

    clean_id = model.name.removeprefix("models/")
    if is_claude_compat_request(http_request):
        return JSONResponse(
            content={
                "type": "model",
                "id": clean_id,
                "display_name": model.displayName or clean_id,
                "created_at": "2025-01-01T00:00:00Z",
            }
        )
    return JSONResponse(
        content={
            "id": clean_id,
            "object": "model",
            "created": 1735689600,
            "owned_by": "google",
        }
    )
