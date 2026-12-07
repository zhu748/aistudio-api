"""Optional, offline oracle. PYTHONPATH points at the selected Python baseline."""
import json
import sys

from fastapi import HTTPException
from pydantic import TypeAdapter, ValidationError
from aistudio_api.api.routes_gemini import _NativeCount, _NativeGenerate, _validate_generation_model
from aistudio_api.api.schemas import GeminiGenerateContentRequest
from aistudio_api.application.api_service_gemini import _has_named_count_declaration
from aistudio_api.application.chat_service import normalize_gemini_request
from aistudio_api.infrastructure.gateway.stream_parser import IncrementalJSONStreamParser
from aistudio_api.infrastructure.gateway.wire_parser import parse_response_chunk
from aistudio_api.infrastructure.utils.common import extract_outer_json
from aistudio_api.domain.errors import TransportError

generate, count = TypeAdapter(_NativeGenerate), TypeAdapter(_NativeCount)

def run(kind, body):
    if kind == "frame":
        return extract_outer_json(body)
    if kind == "eof":
        parser = IncrementalJSONStreamParser()
        chunks = [*parser.feed(body), *parser.finish()]
        return [part.text for row in chunks for part in parse_response_chunk(row).ordered_parts if part.text]
    obj = json.loads(body)
    model = "models/gemini-3.1-pro-preview"
    if kind == "count":
        request = count.validate_python(obj)
        wrapped = request.generateContentRequest
        contents = request.contents or (wrapped.contents if wrapped else None)
        if not contents:
            raise ValueError("missing contents")
        prepared = GeminiGenerateContentRequest(contents=contents, systemInstruction=wrapped.systemInstruction if wrapped else None)
        normalized = normalize_gemini_request(prepared, model)
        if wrapped and _has_named_count_declaration(wrapped):
            raise ValueError("unsupported schema")
    else:
        request = generate.validate_python(obj)
        model = _validate_generation_model(model, request)
        normalized = normalize_gemini_request(request, model, native_schema=True)
    turns = ([normalized.system_instruction] if normalized.system_instruction else []) + normalized.contents
    return [p.text for turn in turns for p in turn.parts if p.text]

out = []
for case in json.load(sys.stdin):
    try:
        out.append(run(case["kind"],case["body"]))
    except (HTTPException, ValidationError, ValueError, TransportError):
        out.append("rejected")
json.dump(out,sys.stdout,ensure_ascii=True,allow_nan=False)
