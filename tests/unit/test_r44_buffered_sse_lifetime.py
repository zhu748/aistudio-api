"""A blocked native -at SSE write should retain the frame, not its two source models."""

import asyncio
import gc
import weakref

import httpx
import pytest
import test_anti_truncation_variants as variants
import test_ordered_tool_routes as wire
import test_signed_part_roundtrip as signed

from aistudio_api.application import api_service_gemini as service
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

route = signed.route
variant_config = variants.variant_config


@pytest.mark.parametrize("sdk", [False, True], ids=["raw", "sdk"])
@pytest.mark.parametrize(("finish", "reason"), [(1, "STOP"), (2, "MAX_TOKENS")])
async def test_buffered_models_released_before_first_send(
    monkeypatch, route, variant_config, sdk, finish, reason
):
    signature = signed.signature("observation")
    image = "QUJD" * 128
    parts = [
        signed.thought("Blue.", "observation").to_wire(),
        AistudioPart(inline_data=("image/png", image)).to_wire(),
    ]
    route.wire.raw = wire.wire(
        [*wire.chunk(parts, finish), None, [6, 2, 8], None, None, None, None, "row-id"]
    )
    refs: dict[str, weakref.ReferenceType[object]] = {}
    finalize = service._finalize_buffered_output

    def watch(output, context, model):
        result = finalize(output, context, model)
        refs["upstream output"] = weakref.ref(output)
        refs["typed response"] = weakref.ref(result[3])
        return result

    monkeypatch.setattr(service, "_finalize_buffered_output", watch)
    writing, accept = asyncio.Event(), asyncio.Event()

    async def observed_app(scope, receive, send):
        async def paused_send(message):
            if not writing.is_set() and message.get("body", b"").startswith(b"data: "):
                writing.set()
                await accept.wait()
            await send(message)

        await route.app(scope, receive, paused_send)

    headers = {"x-anti-truncation": "0"}
    if sdk:
        headers["x-goog-api-client"] = "google-genai-sdk/1.68.0 gl-python/3.12"
    _, body = wire.input_request("native", True)
    async with (
        httpx.AsyncClient(
            transport=httpx.ASGITransport(app=observed_app),
            base_url="http://fixture.invalid",
        ) as client,
        asyncio.timeout(5),
        asyncio.TaskGroup() as group,
    ):
        request = group.create_task(
            client.post(
                "/v1beta/models/gemini-3.7-flash-at:streamGenerateContent",
                json=body,
                headers=headers,
            )
        )
        await writing.wait()
        gc.collect()
        held = {key: ref() is not None for key, ref in refs.items()}
        accept.set()

    assert held == {"upstream output": False, "typed response": False}
    response = request.result()
    assert response.status_code == 200
    frames = wire.sse_events(response.text)
    assert len(frames) == (2 if sdk and finish == 2 else 1)
    assert frames[0]["candidates"][0]["content"]["parts"] == [
        {"text": "Blue.", "thought": True, "thoughtSignature": signature},
        {"inlineData": {"mimeType": "image/png", "data": image}},
    ]
    last = frames[-1]
    assert last["candidates"][0]["finishReason"] == reason
    assert last["usageMetadata"]["totalTokenCount"] == 8
    assert last["responseId"] == "row-id"
    if len(frames) == 2:
        assert last["candidates"][0]["content"]["parts"] == []
