"""The small model-name probe must not hold the body after ASGI receive returns."""

import json

import pytest
from test_client_disconnect import _Client

from aistudio_api.api import request_middleware as middleware
from aistudio_api.config import settings
from aistudio_api.infrastructure.request_context import current_request


class _Scratch(bytearray):
    copied = 0

    def extend(self, data):
        self.copied += len(data)
        return super().extend(data)


@pytest.mark.parametrize("fragmented", [False, True])
@pytest.mark.parametrize(
    ("head", "expected"),
    [
        (b'{"other":{"model":"nested"},"model":"fixture-\\u540d"}', "fixture-名"),
        (b'{"other":{"model":"not-top-level"}}', ""),
        (b'{"model":"malformed",', ""),
    ],
)
async def test_small_model_probe_is_consumed_before_route_waits(
    monkeypatch, fragmented, head, expected
):
    raw = head.ljust(65_536)
    # Check the exact full-body threshold, including a split in the top-level key.
    cut = max(1, head.rfind(b'"model"') + 4)
    chunks = [raw[:cut], raw[cut:]] if fragmented else [raw]
    client = _Client("chat", stream=False, spec_version="2.4")
    client._body_parts = list(chunks)
    scratch = _Scratch()
    observer = middleware._ResponseObserver(metadata_body=scratch)
    monkeypatch.setattr(middleware, "_ResponseObserver", lambda: observer)
    monkeypatch.setattr(settings, "request_history", False)

    async def route(scope, receive, send):
        context = current_request.get()
        assert context is not None
        for idx, chunk in enumerate(chunks):
            message = await receive()
            assert message["type"] == "http.request"
            assert message["body"] == chunk
            if idx < len(chunks) - 1:
                assert message["more_body"] and not context.requested_model
        assert (context.requested_model, context.model) == (expected, expected)
        assert not scratch, "model sniffing retained the completed request body"
        if not fragmented:
            assert not scratch.copied, "a complete chunk needs no staging copy"
        # A slow generation could wait here. Its observer should keep only the name.
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send(
            {"type": "http.response.body", "body": json.dumps(expected).encode()}
        )

    response = middleware.RequestMiddleware(route)
    await response(client.scope, client.receive, client.send)
    assert client.messages[0]["status"] == 200
    assert json.loads(client.messages[-1]["body"]) == expected
    assert response.active == 0 and not client.receiving
