"""The example never opens a second generation request, even after ambiguity."""

from __future__ import annotations

import asyncio
import uuid

import httpx
import pytest
from scripts.examples.reconnect_chat import ATTACH_PATH, chat

FIRST = b'data: {"piece":"first"}\n\n'
SECOND = b'data: {"piece":"' + "❄".encode() + b'"}\n\n'
DONE = b"data: [DONE]\n\n"
HEADERS = {"content-type": "text/event-stream", "x-request-id": "fixed-test-id"}


class Cut(httpx.AsyncByteStream):
    async def __aiter__(self):
        # Cleanly processed first record, interrupted in the next UTF-8 character.
        yield b": heartbeat\n\n" + FIRST + SECOND[: SECOND.index("❄".encode()) + 1]
        raise httpx.ReadError("controlled wire break")


async def test_exact_application_cursor_and_same_identity_after_busy_race() -> None:
    seen: list[tuple[str, str, str | None]] = []
    output: list[bytes] = []

    def fixture(req: httpx.Request) -> httpx.Response:
        key = req.headers["x-aistudio-run-key"]
        assert uuid.UUID(key).version == 4
        assert req.headers["authorization"] == "Bearer fixture-only"
        seen.append((req.method, key, req.url.params.get("after")))
        if req.method == "POST":
            assert len(seen) == 1
            assert req.url.path == "/v1/chat/completions"
            return httpx.Response(200, headers=HEADERS, stream=Cut())
        assert req.url.path == ATTACH_PATH
        assert seen[-1][1] == seen[0][1]
        assert not req.content
        if len(seen) == 2:
            assert "replace" not in req.url.params
            return httpx.Response(409, json={"error": {"code": "still_attached"}})
        assert req.url.params["replace"] == "1"
        return httpx.Response(200, headers=HEADERS, content=SECOND + DONE)

    async with httpx.AsyncClient(
        base_url="http://127.0.0.1",
        transport=httpx.MockTransport(fixture),
        trust_env=False,
    ) as client:
        await chat(
            client,
            credential="fixture-only",
            model="inert",
            prompt="inert",
            deliver=output.append,
        )
    assert [(method, after) for method, _, after in seen] == [
        ("POST", None),
        ("GET", "1"),
        ("GET", "1"),
    ]
    assert output == [FIRST, SECOND, DONE]


async def test_premature_eof_resumes_and_explicit_stop_cancels_same_run() -> None:
    seen: list[tuple[str, str, str | None]] = []
    output: list[bytes] = []
    receiving = asyncio.Event()

    class Partial(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield FIRST + SECOND[:5]

    class Waiting(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield SECOND
            receiving.set()
            await asyncio.Future()

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append(
            (req.method, req.headers["x-aistudio-run-key"], req.url.params.get("after"))
        )
        if req.method == "POST":
            return httpx.Response(200, headers=HEADERS, stream=Partial())
        if req.method == "GET":
            return httpx.Response(200, headers=HEADERS, stream=Waiting())
        return httpx.Response(204)

    async with (
        httpx.AsyncClient(
            base_url="http://127.0.0.1", transport=httpx.MockTransport(fixture)
        ) as client,
        asyncio.TaskGroup() as group,
    ):
        task = group.create_task(
            chat(
                client,
                credential="fixture-only",
                model="inert",
                prompt="inert",
                deliver=output.append,
            )
        )
        async with asyncio.timeout(1):
            await receiving.wait()
        task.cancel()
    assert [(method, after) for method, _, after in seen] == [
        ("POST", None),
        ("GET", "1"),
        ("DELETE", None),
    ]
    assert len({key for _, key, _ in seen}) == 1 and output == [FIRST, SECOND]


@pytest.mark.parametrize("status", [404, 410])
async def test_unknown_or_expired_never_reissues_post(status: int) -> None:
    seen: list[str] = []

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append(req.method)
        if req.method == "POST":
            raise httpx.ConnectError("first request admission is unknown")
        assert req.url.params["after"] == "0"
        return httpx.Response(status, json={"error": {"code": "unavailable"}})

    with pytest.raises(httpx.HTTPStatusError) as error:
        async with httpx.AsyncClient(
            base_url="http://127.0.0.1",
            transport=httpx.MockTransport(fixture),
            trust_env=False,
        ) as client:
            await chat(
                client,
                credential="fixture-only",
                model="inert",
                prompt="inert",
                deliver=lambda _raw: None,
            )
    assert error.value.response.status_code == status
    assert seen == ["POST", "GET"]


async def test_repeated_transport_breaks_stop_with_a_bounded_window() -> None:
    seen: list[str] = []

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append(req.method)
        raise httpx.ReadError("fixture peer is never available")

    with pytest.raises(TimeoutError):
        async with httpx.AsyncClient(
            base_url="http://127.0.0.1",
            transport=httpx.MockTransport(fixture),
            trust_env=False,
        ) as client:
            await chat(
                client,
                credential="fixture-only",
                model="inert",
                prompt="inert",
                deliver=lambda _raw: None,
                attach_seconds=0.16,
            )
    assert seen[0] == "POST" and 2 <= len(seen) <= 4 and set(seen[1:]) == {"GET"}


async def test_consumer_failure_is_not_a_transport_failure() -> None:
    seen: list[str] = []

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append(req.method)
        return httpx.Response(200, headers=HEADERS, stream=Cut())

    def deliver(_record: bytes) -> None:
        raise httpx.ReadError("side effect did not commit")

    with pytest.raises(RuntimeError, match="consumer did not complete") as error:
        async with httpx.AsyncClient(
            base_url="http://127.0.0.1",
            transport=httpx.MockTransport(fixture),
            trust_env=False,
        ) as client:
            await chat(
                client,
                credential="fixture-only",
                model="inert",
                prompt="inert",
                deliver=deliver,
            )
    assert isinstance(error.value.__cause__, httpx.ReadError)
    assert seen == ["POST"]


async def test_attach_deadline_does_not_cancel_healthy_slow_response_body() -> None:
    seen: list[tuple[str, str | None]] = []
    output: list[bytes] = []

    class Slow(httpx.AsyncByteStream):
        async def __aiter__(self):
            # The attach headers are already valid. This pause is longer than
            # the attach deadline, but the live response is not interrupted.
            await asyncio.sleep(0.10)
            yield SECOND + DONE

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append((req.method, req.url.params.get("after")))
        return httpx.Response(
            200, headers=HEADERS, stream=Cut() if req.method == "POST" else Slow()
        )

    async with httpx.AsyncClient(
        base_url="http://127.0.0.1",
        transport=httpx.MockTransport(fixture),
        trust_env=False,
    ) as client:
        await chat(
            client,
            credential="fixture-only",
            model="inert",
            prompt="inert",
            deliver=output.append,
            attach_seconds=0.05,
        )
    assert seen == [("POST", None), ("GET", "1")]
    assert output == [FIRST, SECOND, DONE]


async def test_applied_done_is_terminal_even_if_transport_close_errors() -> None:
    seen: list[str] = []
    output: list[bytes] = []
    tried_read_after_done = False

    class NoEOF(httpx.AsyncByteStream):
        async def __aiter__(self):
            nonlocal tried_read_after_done
            yield FIRST + DONE
            tried_read_after_done = True
            raise httpx.RemoteProtocolError("EOF lost")

        async def aclose(self):
            raise httpx.ReadError("controlled close error after terminal record")

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append(req.method)
        return httpx.Response(200, headers=HEADERS, stream=NoEOF())

    async with httpx.AsyncClient(
        base_url="http://127.0.0.1",
        transport=httpx.MockTransport(fixture),
        trust_env=False,
    ) as client:
        await chat(
            client,
            credential="fixture-only",
            model="inert",
            prompt="inert",
            deliver=output.append,
        )
    assert seen == ["POST"]
    assert output == [FIRST, DONE]
    assert not tried_read_after_done


async def test_header_only_reconnect_does_not_restart_the_outage_budget() -> None:
    seen: list[tuple[str, str | None]] = []

    class NoProgress(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield b": heartbeat\n\n"
            await asyncio.sleep(0.07)
            raise httpx.RemoteProtocolError("lost again without any complete event")

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append((req.method, req.url.params.get("after")))
        return httpx.Response(
            200, headers=HEADERS, stream=Cut() if req.method == "POST" else NoProgress()
        )

    with pytest.raises(TimeoutError):
        async with httpx.AsyncClient(
            base_url="http://127.0.0.1",
            transport=httpx.MockTransport(fixture),
            trust_env=False,
        ) as client:
            await chat(
                client,
                credential="fixture-only",
                model="inert",
                prompt="inert",
                deliver=lambda _raw: None,
                attach_seconds=0.045,
            )
    assert seen == [("POST", None), ("GET", "1")]


async def test_progress_allows_one_new_outage_window() -> None:
    seen: list[tuple[str, str | None]] = []
    output: list[bytes] = []

    class ProgressThenCut(httpx.AsyncByteStream):
        async def __aiter__(self):
            await asyncio.sleep(0.10)
            yield SECOND
            raise httpx.ReadError("later, after the next event was accepted")

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append((req.method, req.url.params.get("after")))
        if req.method == "POST":
            return httpx.Response(200, headers=HEADERS, stream=Cut())
        if req.url.params["after"] == "1":
            return httpx.Response(200, headers=HEADERS, stream=ProgressThenCut())
        assert req.url.params["after"] == "2"
        return httpx.Response(200, headers=HEADERS, content=DONE)

    async with httpx.AsyncClient(
        base_url="http://127.0.0.1",
        transport=httpx.MockTransport(fixture),
        trust_env=False,
    ) as client:
        await chat(
            client,
            credential="fixture-only",
            model="inert",
            prompt="inert",
            deliver=output.append,
            attach_seconds=0.05,
        )
    assert seen == [("POST", None), ("GET", "1"), ("GET", "2")]
    assert output == [FIRST, SECOND, DONE]


async def test_applied_gateway_error_is_a_terminal_failure_not_a_retry() -> None:
    seen: list[str] = []
    output: list[bytes] = []
    failure = b'data: {"error":{"message":"fixture breakdown"}}\n\n'
    nested = b'data: {"choices":[{"delta":{"content":"error"}}]}\n\n'

    class ErrorThenCut(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield nested + failure
            pytest.fail("the terminal error should finish consumption immediately")

    def fixture(req: httpx.Request) -> httpx.Response:
        seen.append(req.method)
        return httpx.Response(200, headers=HEADERS, stream=ErrorThenCut())

    with pytest.raises(RuntimeError, match="terminal Chat error"):
        async with httpx.AsyncClient(
            base_url="http://127.0.0.1",
            transport=httpx.MockTransport(fixture),
            trust_env=False,
        ) as client:
            await chat(
                client,
                credential="fixture-only",
                model="inert",
                prompt="inert",
                deliver=output.append,
            )
    assert seen == ["POST"]
    assert output == [nested, failure]
