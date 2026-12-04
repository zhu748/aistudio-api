"""One real journal, manually fenced ASGI sockets, and no upstream/network."""

from __future__ import annotations

import asyncio
import json
from contextlib import aclosing
from dataclasses import dataclass, field

import pytest
from starlette.types import Message

from aistudio_api.api.request_replay import (
    Replay,
    ReplayError,
    SSERecords,
    is_data_record,
)
from aistudio_api.application.responses_delivery import ResponsesStreamDelivery
from aistudio_api.application.responses_service import responses_stream_adapter

SSE = b"text/event-stream; charset=utf-8"
JSON = b"application/json"


def start(mime: bytes = SSE, *, status: int = 200) -> Message:
    return {
        "type": "http.response.start",
        "status": status,
        "headers": [
            (b"Content-Type", mime),
            (b"x-request-id", b"one-id"),
            (b"set-cookie", b"private"),
            (b"access-control-allow-origin", b"https://stale.invalid"),
            (b"content-length", b"0"),
        ],
    }


def body(data: bytes = b"", *, eof: bool = False) -> Message:
    return {"type": "http.response.body", "body": data, "more_body": not eof}


@dataclass
class Budget:
    ceiling: int = 10_000
    used: int = 0

    def reserve(self, delta: int) -> bool:
        total = self.used + delta
        assert total >= 0
        if total > self.ceiling:
            return False
        self.used = total
        return True


@dataclass
class Socket:
    blocked_body: bytes | None = None
    blocked: asyncio.Event = field(default_factory=asyncio.Event)
    released: asyncio.Event = field(default_factory=asyncio.Event)
    messages: list[Message] = field(default_factory=list)
    incoming: asyncio.Queue[Message] = field(default_factory=asyncio.Queue)

    async def send(self, message: Message) -> None:
        if self.blocked_body is not None and message.get("body") == self.blocked_body:
            self.blocked.set()
            await self.released.wait()
        self.messages.append(message)

    def cut(self) -> None:
        self.incoming.put_nowait({"type": "http.disconnect"})

    @property
    def bodies(self) -> list[bytes]:
        return [m["body"] for m in self.messages if m.get("body")]


async def serve(
    replay: Replay,
    socket: Socket,
    epoch: int,
    *,
    origin: str | None = None,
    send_timeout: float = 2,
) -> None:
    try:
        await replay.serve(
            epoch,
            socket.incoming.get,
            socket.send,
            origin=origin,
            send_timeout=send_timeout,
        )
    finally:
        replay.detach(epoch)


def test_native_record_boundaries_do_not_depend_on_chunking() -> None:
    records = [
        b"\n",
        b": keepalive\r\n\r\n",
        b": actual comment\r\nevent: ping\rdata: {}\r\r",
        b"data\r\n\r",
        b"data: " + "连续✨".encode() + b"\r\ndata: [DONE]\n\n",
        b"event: never-count\n\n",
        b"database: no\n: data: also no\r\r",
    ]
    # A CR immediately before LF forms CRLF, including across chunk boundaries.
    wire = b"".join(records)
    assert [is_data_record(x) for x in records] == [0, 0, 1, 1, 1, 0, 0]
    for cut in range(len(wire) + 1):
        split = SSERecords()
        assert [
            *split.feed(wire[:cut]),
            *split.feed(b""),
            *split.feed(wire[cut:], final=True),
        ] == records, cut
    split = SSERecords()
    assert [emitted for ch in wire for emitted in split.feed(bytes((ch,)))] + list(
        split.feed(b"", final=True)
    ) == records


async def test_backpressure_then_disconnect_replays_only_unapplied_records() -> None:
    budget = Budget()
    committed: list[Message] = []
    accepted: list[Message] = []
    replay = Replay(reserve=budget.reserve, accepted=accepted.append)
    initial = replay.attach(0, initial=True)
    first, second, third = (
        b"data: first\n\n",
        b"event: ping\ndata: {}\n\n",
        b"data: [DONE]\n\n",
    )
    old = Socket(blocked_body=second)
    physical = asyncio.create_task(
        serve(replay, old, initial, origin="https://first.example")
    )
    async with asyncio.timeout(3):
        msg = start()
        msg["headers"].extend(
            [(b"www-authenticate", b"one"), (b"www-authenticate", b"two")]
        )
        await replay.publish(msg, committed.append)
        await replay.publish(body(b": keepalive\n\n"), committed.append)
        await replay.publish(body(first), committed.append)
        stalls = asyncio.create_task(replay.publish(body(second), committed.append))
        await old.blocked.wait()
        assert not stalls.done()
        assert [m.get("body") for m in accepted if m.get("body")] == [
            b": keepalive\n\n",
            first,
        ]
        assert [m["body"] for m in committed if m.get("body")] == [first, second]
        with pytest.raises(ReplayError, match="still_attached"):
            replay.attach(1)
        old.cut()
        await physical
        await stalls
        await replay.publish(body(third[:4]), committed.append)
        assert budget.used == len(first + second + third[:4])
        with pytest.raises(ReplayError, match="invalid_cursor"):
            replay.attach(3)
        await replay.publish(body(third[4:], eof=True), committed.append)
        replay.finish()
        assert len(accepted) == 3  # first start, heartbeat, first body
        for cursor, suffix in [
            (1, [second, third]),
            (0, [first, second, third]),
            (3, []),
        ]:
            new = Socket()
            epoch = replay.attach(cursor)
            replay.detach(initial)  # a late old disconnect must not fence this lease
            await serve(replay, new, epoch, origin="https://second.example")
            assert new.bodies == suffix
            assert new.messages[-1] == body(eof=True)
            head = new.messages[0]["headers"]
            assert dict(head) == {
                b"content-type": SSE,
                b"x-request-id": b"one-id",
                b"www-authenticate": b"two",
                b"cache-control": b"no-store, no-transform",
                b"x-accel-buffering": b"no",
                b"vary": b"Origin",
                b"access-control-allow-origin": b"https://second.example",
                b"access-control-allow-credentials": b"true",
                b"access-control-expose-headers": b"X-Request-Id",
            }
            assert [v for k, v in head if k == b"www-authenticate"] == [b"one", b"two"]
    assert [m["body"] for m in committed if m.get("body")] == [first, second, third]
    assert budget.used == len(first + second + third)
    replay.close()
    replay.finish()
    replay.close()
    assert budget.used == 0


@pytest.mark.parametrize("status", [200, 422, 429])
async def test_json_is_replayed_once_as_complete_original_document(status: int) -> None:
    budget = Budget()
    committed: list[Message] = []
    accepted: list[Message] = []
    replay = Replay(reserve=budget.reserve, accepted=accepted.append)
    original = Socket()
    epoch = replay.attach(0, initial=True)
    transport = asyncio.create_task(serve(replay, original, epoch))
    payload = b'  {"value":"' + "❄".encode() + b'"}\n '
    async with asyncio.timeout(3):
        await replay.publish(start(JSON, status=status), committed.append)
        await replay.publish(body(b" \n"), committed.append)
        await replay.publish(body(payload[:14]), committed.append)
        assert original.bodies == [b" \n"]
        original.cut()
        await transport
        assert [m.get("body") for m in accepted] == [None, b" \n"]
        await replay.publish(body(payload[14:]), committed.append)
        assert budget.used == len(payload)
        with pytest.raises(ReplayError, match="invalid_cursor"):
            replay.attach(1)
        await replay.publish(body(eof=True), committed.append)
        replay.finish()
        assert accepted[-1] == body(b" \n")
        attached = Socket()
        await serve(replay, attached, replay.attach(0))
    assert attached.messages[0]["status"] == status
    assert attached.messages[1:] == [body(payload, eof=True)]
    assert accepted[-1] == body(payload, eof=True)
    assert [m.get("body") for m in committed] == [None, payload, b""]
    replay.close()
    assert budget.used == 0


@pytest.mark.parametrize(
    ("limit", "events", "chunks"),
    [
        (24, 64, [body(b"x" * 25)]),  # reject before copying a source chunk
        (24, 64, [body(b"x" * 13), body(b"x" * 12)]),  # one oversized split record
        (
            24,
            64,
            [body(b"data: a\n\n" * 2), body(b"data: b\n\n")],
        ),  # full retained prefix
        (128, 1, [body(b"data: a\n\ndata: b\n\n")]),  # tiny-event defense
        (128, 64, [body(b"data: a\n\ndata: partial", eof=True)]),
        (128, 64, [body(b"id: never-drop-silently\n\n")]),
    ],
)
async def test_limit_or_incomplete_is_never_successful_eof(
    limit: int, events: int, chunks: list[Message]
) -> None:
    budget = Budget()
    seen: list[Message] = []
    replay = Replay(
        reserve=budget.reserve,
        accepted=seen.append,
        max_bytes=limit,
        max_events=events,
    )
    await replay.publish(start(), seen.append)
    for chunk in chunks[:-1]:
        await replay.publish(chunk, seen.append)
    with pytest.raises(ReplayError, match="replay_unavailable"):
        await replay.publish(chunks[-1], seen.append)
    with pytest.raises(ReplayError, match="replay_unavailable"):
        replay.attach(0)
    assert not any(m == body(eof=True) for m in seen)
    assert budget.used == 0


async def test_global_budget_includes_partial_and_contention_is_released() -> None:
    budget = Budget(12)
    good = Replay(reserve=budget.reserve, accepted=lambda _m: None)
    other = Replay(reserve=budget.reserve, accepted=lambda _m: None)
    for item in (good, other):
        await item.publish(start(), lambda _m: None)
    await good.publish(body(b"data: ab"), lambda _m: None)
    assert budget.used == 8
    with pytest.raises(ReplayError, match="replay_unavailable"):
        await other.publish(body(b"data:"), lambda _m: None)
    assert budget.used == 8
    await good.publish(body(b"\n\n", eof=True), lambda _m: None)
    assert budget.used == 10
    good.close()
    assert budget.used == 0


async def test_header_bounds_and_trailers_fail_without_retained_payload() -> None:
    bodies: list[Message] = []
    for msg in (
        {**start(), "trailers": True},
        {**start(), "headers": [(b"retry-after", b"x" * 8192)]},
        {**start(), "headers": [(b"www-authenticate", b"")] * 33},
    ):
        budget = Budget()
        replay = Replay(reserve=budget.reserve, accepted=bodies.append)
        with pytest.raises(ReplayError, match="replay_unavailable"):
            await replay.publish(msg, bodies.append)
        assert budget.used == 0
    assert bodies == []


async def test_known_disconnect_beats_a_noop_send_and_never_accepts_any_bytes() -> None:
    accepted: list[Message] = []
    replay = Replay(reserve=Budget().reserve, accepted=accepted.append)
    await replay.publish(start(), lambda _m: None)
    await replay.publish(body(b"data: orphan\n\n", eof=True), lambda _m: None)
    socket = Socket()
    socket.cut()
    await serve(replay, socket, replay.attach(0))
    assert not socket.messages and not accepted


async def test_blocked_transport_times_out_without_cancelling_the_journal() -> None:
    accepted: list[Message] = []
    replay = Replay(reserve=Budget().reserve, accepted=accepted.append)
    frame = b"data: not sent yet\n\n"
    socket = Socket(blocked_body=frame)
    attempt = asyncio.create_task(
        serve(replay, socket, replay.attach(0), send_timeout=0.1)
    )
    async with asyncio.timeout(3):
        await replay.publish(start(), lambda _m: None)
        publication = asyncio.create_task(replay.publish(body(frame), lambda _m: None))
        await socket.blocked.wait()
        with pytest.raises(OSError, match="timed out"):
            await attempt
        await publication
        await replay.publish(body(eof=True), lambda _m: None)
        assert len(accepted) == 1
        new = Socket()
        await serve(replay, new, replay.attach(0))
    assert new.bodies == [frame]


async def test_cancelled_heartbeat_does_not_consume_or_drop_a_new_slot() -> None:
    budget = Budget()
    replay = Replay(reserve=budget.reserve, accepted=lambda _m: None)
    heartbeat = b": keepalive\n\n"
    socket = Socket(blocked_body=heartbeat)
    attempt = asyncio.create_task(serve(replay, socket, replay.attach(0)))
    async with asyncio.timeout(3):
        await replay.publish(start(), lambda _m: None)
        blocked = asyncio.create_task(replay.publish(body(heartbeat), lambda _m: None))
        await socket.blocked.wait()
        assert budget.used == len(heartbeat)
        blocked.cancel()
        with pytest.raises(asyncio.CancelledError):
            await blocked
        assert budget.used == 0
        sent = asyncio.create_task(replay.publish(body(heartbeat), lambda _m: None))
        # Wait for the second producer to acquire the now available publish lock.
        while not budget.used:
            await asyncio.sleep(0)
        socket.released.set()
        await sent
        await replay.publish(body(eof=True), lambda _m: None)
        await attempt
    assert socket.bodies == [heartbeat, heartbeat]
    assert budget.used == 0


async def test_incomplete_live_stream_aborts_after_headers_not_with_eof() -> None:
    budget = Budget()
    replay = Replay(reserve=budget.reserve, accepted=lambda _m: None)
    initial = Socket()
    attempt = asyncio.create_task(serve(replay, initial, replay.attach(0)))
    async with asyncio.timeout(3):
        await replay.publish(start(), lambda _m: None)
        await replay.publish(body(b"data: incomplete"), lambda _m: None)
        replay.finish()
        with pytest.raises(OSError, match="incomplete replay"):
            await attempt
    assert len(initial.messages) == 1
    assert budget.used == 0


@pytest.mark.parametrize("prefix_length", [0, 5])
async def test_responses_failure_is_generated_from_journal_not_socket(
    prefix_length: int,
) -> None:
    ledger = ResponsesStreamDelivery()
    accepted: list[Message] = []
    hooks = []
    replay = Replay(reserve=Budget().reserve, accepted=accepted.append)

    async def source():
        for text in ("α-first.", "β-offline.", "γ-encoded-only."):
            yield {"candidates": [{"content": {"parts": [{"text": text}]}}]}
        await asyncio.Event().wait()

    def commit(message: Message) -> None:
        if message.get("body", b"").startswith(b"event: response."):
            ledger.accept(message["body"])

    journal = []
    original = Socket()
    transport: asyncio.Task[None] | None = None
    async with (
        asyncio.timeout(3),
        aclosing(
            responses_stream_adapter(
                source(),
                requested_model="sample",
                delivery=ledger,
                register_failure=hooks.append,
            )
        ) as stream,
    ):
        await replay.publish(start(), commit)
        if prefix_length:
            transport = asyncio.create_task(serve(replay, original, replay.attach(0)))
        for _ in range(6):
            frame = (await anext(stream)).encode()
            journal.append(frame)
            if len(journal) == prefix_length + 1 and prefix_length:
                assert transport is not None
                original.cut()
                await transport
            await replay.publish(body(frame), commit)
        encoded_only = (await anext(stream)).encode()
        assert b"encoded-only" in encoded_only
        assert ledger.sequence == 5
        for frame in hooks[0]("hard deadline"):
            journal.append(frame.encode())
            await replay.publish(body(journal[-1]), commit)
        await replay.publish(body(eof=True), commit)
        assert ledger.sequence == 5  # begin_failure freezes the production cursor
        after = Socket()
        await serve(replay, after, replay.attach(prefix_length))
    assert original.bodies + after.bodies == journal
    events = [json.loads(frame.split(b"\ndata: ", 1)[1]) for frame in journal]
    assert [e["sequence_number"] for e in events] == list(range(len(events)))
    assert events[-1]["type"] == "response.failed"
    assert events[-1]["response"]["id"] == events[0]["response"]["id"]
    assert (
        events[-1]["response"]["output"][0]["content"][0]["text"]
        == "α-first.β-offline."
    )
    assert b"encoded-only" not in b"".join(journal)


@pytest.mark.parametrize("stage", ["start", "unary", "sse-terminal", "eof"])
@pytest.mark.parametrize("suppress_cancel", [False, True])
async def test_close_cancels_an_ambiguous_physical_write_without_accepting(
    stage: str, suppress_cancel: bool
) -> None:
    budget = Budget()
    accepted: list[Message] = []
    replay = Replay(reserve=budget.reserve, accepted=accepted.append)
    target = {
        "start": "http.response.start",
        "unary": b"{}",
        "sse-terminal": b"data: [DONE]\n\n",
        "eof": b"",
    }[stage]
    start_write, cancelled, release = asyncio.Event(), asyncio.Event(), asyncio.Event()

    async def send(message: Message) -> None:
        if message.get("body", message["type"]) == target:
            start_write.set()
            try:
                await release.wait()
            except asyncio.CancelledError:
                cancelled.set()
                if not suppress_cancel:
                    raise

    async def receive() -> Message:
        await asyncio.Event().wait()
        raise AssertionError("unreachable")

    await replay.publish(start(JSON if stage == "unary" else SSE), lambda _m: None)
    if stage != "start":
        payload = b"{}" if stage == "unary" else b"data: [DONE]\n\n"
        await replay.publish(body(payload, eof=True), lambda _m: None)
    epoch = replay.attach(0)
    async with asyncio.timeout(3):
        transport = asyncio.create_task(
            replay.serve(epoch, receive, send, origin=None, send_timeout=2)
        )
        await start_write.wait()
        before_close = list(accepted)
        replay.close()
        await cancelled.wait()
        release.set()
        with pytest.raises(OSError, match="incomplete replay"):
            await transport
    assert accepted == before_close
    assert not any(m == body(eof=True) for m in accepted)
    assert budget.used == 0
    replay.detach(epoch)
    with pytest.raises(ReplayError, match="replay_unavailable"):
        replay.attach(0)


async def test_close_before_write_returns_410_and_same_epoch_cannot_serve_twice() -> (
    None
):
    replay = Replay(reserve=Budget().reserve, accepted=lambda _m: None)
    epoch = replay.attach(0)
    reading = asyncio.Event()

    async def receive() -> Message:
        reading.set()
        await asyncio.Event().wait()
        raise AssertionError("unreachable")

    async def send(_message: Message) -> None:
        pytest.fail("unavailable journal has no headers to send")

    async with asyncio.timeout(3):
        old = asyncio.create_task(
            replay.serve(epoch, receive, send, origin=None, send_timeout=2)
        )
        await reading.wait()
        with pytest.raises(ReplayError, match="still_attached"):
            await replay.serve(epoch, receive, send, origin=None, send_timeout=2)
        replay.close()
        with pytest.raises(ReplayError, match="replay_unavailable") as exc:
            await old
        assert exc.value.status == 410
    replay.detach(epoch)


async def test_canonical_completion_is_visible_before_send_and_producer_cleanup() -> (
    None
):
    replay = Replay(reserve=Budget().reserve, accepted=lambda _m: None)
    attachment = Socket(blocked_body=b"{}")
    physical = asyncio.create_task(serve(replay, attachment, replay.attach(0)))
    async with asyncio.timeout(3):
        await replay.publish(start(JSON), lambda _m: None)
        assert not replay.complete
        result = asyncio.create_task(
            replay.publish(body(b"{}", eof=True), lambda _m: None)
        )
        await attachment.blocked.wait()
        assert replay.complete and not result.done()
        assert not attachment.bodies
        attachment.cut()
        await physical
        await result
    assert replay.complete
    replay.finish()
    assert replay.complete
    replay.close()
    assert not replay.complete
