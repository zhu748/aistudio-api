"""HTTP and Gemini SSE response helpers."""

from __future__ import annotations

from fastapi.responses import JSONResponse
from pydantic import TypeAdapter

from aistudio_api.api.response_models import (
    GeminiFunctionCallPayload,
    GeminiFunctionResponsePayload,
    GeminiInlineDataResponse,
    GeminiPartResponse,
    GeminiUsageMetadata,
)
from aistudio_api.domain.models import GeneratedImage, ResponsePart
from aistudio_api.infrastructure.gateway.wire_parser import PositionalTextCall
from aistudio_api.infrastructure.gateway.wire_types import (
    CODE_RESULT_OUTCOMES,
    status_only_code_outcome,
)

_report_json = TypeAdapter(dict[str, object])


class ReportResponse(JSONResponse):
    """Encode a large report directly to bytes on its aggregation worker."""

    def render(self, content: dict[str, object]) -> bytes:
        return _report_json.dump_json(content)


def _coerce_usage_int(value: object) -> int:
    if isinstance(value, bool):
        return 0
    if isinstance(value, int):
        return value
    if isinstance(value, float) and value.is_integer():
        return int(value)
    if isinstance(value, str):
        stripped = value.strip()
        if stripped and (
            stripped.isdigit() or (stripped[0] in "+-" and stripped[1:].isdigit())
        ):
            return int(stripped)
    return 0


def to_gemini_usage_metadata(
    usage: dict[str, object] | None = None,
) -> GeminiUsageMetadata:
    usage = usage or {}
    completion_details = usage.get("completion_tokens_details")
    if not isinstance(completion_details, dict):
        completion_details = {}
    reasoning_tokens = _coerce_usage_int(completion_details.get("reasoning_tokens"))
    visible_tokens = _coerce_usage_int(completion_details.get("visible_tokens"))
    completion_tokens = _coerce_usage_int(usage.get("completion_tokens"))
    if completion_tokens == 0:
        completion_tokens = visible_tokens + reasoning_tokens
    # Gemini counts visible candidates and thoughts separately. The internal
    # completion_tokens (and OpenAI output_tokens) includes both.
    candidates_tokens = (
        visible_tokens
        if "visible_tokens" in completion_details
        else max(0, completion_tokens - reasoning_tokens)
    )
    prompt_tokens = _coerce_usage_int(usage.get("prompt_tokens"))
    total_tokens = _coerce_usage_int(usage.get("total_tokens"))
    if total_tokens == 0 and (prompt_tokens or completion_tokens):
        total_tokens = prompt_tokens + completion_tokens
    raw_cached = usage.get("cached_tokens")
    cached_tokens = (
        _coerce_usage_int(raw_cached)
        if raw_cached is not None and not isinstance(raw_cached, bool)
        else None
    )
    return GeminiUsageMetadata(
        promptTokenCount=prompt_tokens,
        candidatesTokenCount=candidates_tokens,
        thoughtsTokenCount=reasoning_tokens,
        totalTokenCount=total_tokens,
        cachedContentTokenCount=cached_tokens,
    )


def _image_inline_data(image: GeneratedImage) -> GeminiInlineDataResponse:
    """图片 → inlineData 响应模型；直接复用上游原始 base64，免全量重编码。"""
    return GeminiInlineDataResponse(mimeType=image.mime, data=image.raw_b64)


def _tool_part_fields(value: dict[str, object], payload_key: str) -> dict[str, object]:
    """Keep sparse wire updates sparse until the response-level assembly."""
    fields: dict[str, object] = (
        PositionalTextCall(value.argument_text)
        if payload_key == "args" and isinstance(value, PositionalTextCall)
        else {}
    )
    name = value.get("name")
    if isinstance(name, str) and name:
        fields["name"] = name
    call_id = value.get("call_id") or value.get("id")
    if isinstance(call_id, str) and call_id:
        fields["id"] = call_id
    for key in (payload_key, "args", "arguments"):
        if key in value and value[key] is not None:
            fields[payload_key] = value[key]
            break
    return fields


_CODE_LANGUAGES = {0: "LANGUAGE_UNSPECIFIED", 1: "PYTHON"}
_CODE_OUTCOMES = {0: "OUTCOME_UNSPECIFIED", **CODE_RESULT_OUTCOMES}


def _code_fields(
    raw: object, enums: dict[int, str], kind: str, payload_key: str
) -> dict[str, object] | None:
    if isinstance(raw, str):
        return {kind: enums[0], payload_key: raw}
    if not isinstance(raw, list):
        return None
    if len(raw) > 1 and isinstance(raw[1], str):
        tag = raw[0]
        status = enums.get(tag, enums[0]) if isinstance(tag, int) else enums[0]
        fields: dict[str, object] = {kind: status, payload_key: raw[1]}
    elif kind == "outcome" and (outcome := status_only_code_outcome(raw)) is not None:
        fields = {kind: outcome}
    else:
        return None
    if len(raw) > 2 and isinstance(raw[2], str) and raw[2]:
        fields["id"] = raw[2]
    return fields


def encode_response_part(part: ResponsePart) -> dict[str, object]:
    """Render a decoded Part without folding it into neighboring parts."""
    fields: dict[str, object] = {}
    if part.text_present:
        fields["text"] = part.text
    if part.thought:
        fields["thought"] = True
    if part.thought_signature:
        fields["thoughtSignature"] = part.thought_signature
    if part.image is not None:
        fields["inlineData"] = _image_inline_data(part.image).model_dump()
    if part.file_data is not None:
        fields["fileData"] = part.file_data
    if part.video_metadata is not None:
        fields["videoMetadata"] = part.video_metadata
    if part.function_call is not None:
        fields["functionCall"] = _tool_part_fields(part.function_call, "args")
    if part.function_response is not None:
        response = _tool_part_fields(part.function_response, "response")
        if response.get("name"):
            fields["functionResponse"] = response
    for raw, key, enums, kind, payload in (
        (part.executable_code, "executableCode", _CODE_LANGUAGES, "language", "code"),
        (
            part.code_execution_result,
            "codeExecutionResult",
            _CODE_OUTCOMES,
            "outcome",
            "output",
        ),
    ):
        code = _code_fields(raw, enums, kind, payload)
        if code is not None:
            fields[key] = code
    return fields


def to_gemini_parts(
    content: str,
    function_calls: list[dict[str, object]] | None = None,
    function_responses: list[dict[str, object]] | None = None,
    thinking: str = "",
    images: list[GeneratedImage] | None = None,
    reasoning_images: list[GeneratedImage] | None = None,
    thought_signature: str = "",
) -> list[GeminiPartResponse]:
    parts: list[GeminiPartResponse] = []
    if thinking:
        parts.append(GeminiPartResponse(text=thinking, thought=True))
    for image in reasoning_images or []:
        parts.append(
            GeminiPartResponse(
                thought=True,
                thoughtSignature=image.thought_signature or None,
                inlineData=_image_inline_data(image),
            )
        )
    if content:
        parts.append(GeminiPartResponse(text=content))
    for image in images or []:
        parts.append(
            GeminiPartResponse(
                thoughtSignature=image.thought_signature or None,
                inlineData=_image_inline_data(image),
            )
        )
    for function_call in function_calls or []:
        fc_name = str(function_call.get("name") or "unknown")
        payload = GeminiFunctionCallPayload(name=fc_name)
        if "args" in function_call:
            payload.args = function_call["args"]
        elif "arguments" in function_call:
            payload.args = function_call["arguments"]
        else:
            raw_val = function_call.get("raw")
            if isinstance(raw_val, list) and len(raw_val) > 1:
                payload.args = raw_val[1]
        if payload.args is None:
            payload.args = {}
        fc_id = function_call.get("call_id") or function_call.get("id")
        if fc_id:
            payload.id = str(fc_id)
        sig = str(function_call.get("thought_signature") or "") or None
        parts.append(GeminiPartResponse(functionCall=payload, thoughtSignature=sig))
    for function_response in function_responses or []:
        fr_name = str(function_response.get("name") or "unknown")
        resp_payload = GeminiFunctionResponsePayload(name=fr_name)
        if "args" in function_response:
            resp_payload.response = function_response["args"]
        elif "arguments" in function_response:
            resp_payload.response = function_response["arguments"]
        else:
            raw_val = function_response.get("raw")
            if isinstance(raw_val, list) and len(raw_val) > 1:
                resp_payload.response = raw_val[1]
        fr_id = function_response.get("call_id") or function_response.get("id")
        if fr_id:
            resp_payload.id = str(fr_id)
        parts.append(GeminiPartResponse(functionResponse=resp_payload))
    # Browser streams can send the signature in a final empty-text part, after
    # all visible content. Preserve that opaque carrier in buffered responses,
    # without assigning it to an unrelated thinking/image/function part.
    if thought_signature and not any(
        part.thoughtSignature == thought_signature for part in parts
    ):
        parts.append(GeminiPartResponse(text="", thoughtSignature=thought_signature))
    if not parts:
        parts.append(GeminiPartResponse(text=""))
    return parts
