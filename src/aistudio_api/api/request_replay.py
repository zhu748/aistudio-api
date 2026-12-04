"""One bounded, process-local response journal. Only used for opted-in model calls.

A journal commit is NOT a successful socket write, and neither is proof that an
application consumed the event. Authentication, TTLs and task ownership live outside.
"""

from __future__ import annotations

import asyncio
import re
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field

import anyio
from starlette.types import Message, Receive, Send

_EOL = re.compile(rb"[\r\n]")
_DATA = re.compile(rb"(?:^|(?<=[\r\n]))data(?=[:\r\n])")
_STATEFUL_CONTROL = re.compile(rb"(?:^|(?<=[\r\n]))(?:id|retry)(?=[:\r\n])")
_SAFE_HEADERS = {b"content-type", b"x-request-id", b"retry-after", b"www-authenticate"}
_MAX_HEADER_BYTES = 8192
_MAX_HEADERS = 32
_MAX_BYTES = 4 * 1024 * 1024
_MAX_EVENTS = 4096


class ReplayError(Exception):
    def __init__(self, status: int, code: str) -> None:
        super().__init__(code)
        self.status = status
        self.code = code


def is_data_record(record: bytes) -> bool:
    """The wire has a data field (including an explicitly empty data field).

    A blank block, comment, or event name by itself does not dispatch an event.
    No JSON parsing, typed-SDK filtering, injected id, or re-encoding.
    """
    return _DATA.search(record) is not None


class SSERecords:
    """Incrementally split raw records, preserving LF, CRLF and CR across chunks.

    Only carry an incomplete record. Do not repeatedly rescan its prefix on tiny
    chunks. The optional charge runs *before* retaining each piece; the caller
    owns those byte reservations until the completed record is dropped.
    """

    def __init__(
        self, max_bytes: int = _MAX_BYTES, charge: Callable[[int], None] | None = None
    ) -> None:
        self.limit = max_bytes
        self._charge = charge
        self._tail = bytearray()
        self._line_has_text = False
        self._cr = False

    def _piece(self, data: bytes, start: int, end: int, *, complete: bool) -> bytes:
        n = end - start
        if n + len(self._tail) > self.limit:
            raise ReplayError(410, "replay_unavailable")
        if n and self._charge:
            self._charge(n)
        if complete and not self._tail:
            return data if start == 0 and end == len(data) else data[start:end]
        self._tail.extend(memoryview(data)[start:end])
        if not complete:
            return b""
        record = bytes(self._tail)
        self._tail.clear()
        return record

    def feed(self, data: bytes, *, final: bool = False) -> Iterator[bytes]:
        start = pos = 0
        if self._cr and (data or final):
            # A CR at the previous chunk's end is one terminator, whether or
            # not this chunk supplies an LF. Keep its exact bytes in the record.
            self._cr = False
            pos = int(data.startswith(b"\n"))
            if not self._line_has_text:
                yield self._piece(data, 0, pos, complete=True)
                start = pos
            self._line_has_text = False
        while match := _EOL.search(data, pos):
            i = match.start()
            blank = not self._line_has_text and i == pos
            pos = i + 1
            if data[i] == 13:
                if pos == len(data) and not final:
                    self._line_has_text = not blank
                    self._cr = True
                    break
                if data[pos : pos + 1] == b"\n":
                    pos += 1
            self._line_has_text = False
            if blank:
                yield self._piece(data, start, pos, complete=True)
                start = pos
        if pos < len(data):
            self._line_has_text = True
        if start < len(data):
            self._piece(data, start, len(data), complete=False)
        if final and self._tail:
            # Never turn a truncated event into a successful replay/EOF.
            raise ReplayError(410, "replay_unavailable")


@dataclass(slots=True)
class _Attachment:
    epoch: int
    after: int
    started: bool = False
    completed: bool = False
    heartbeat: tuple[bytes] | None = None
    writer: asyncio.Task[None] | None = None
    writing: bool = False
    close_aborted: bool = False
    replaced: bool = False
    stopped: asyncio.Event = field(default_factory=asyncio.Event)


def _body(data: bytes = b"", *, eof: bool = False) -> Message:
    return {"type": "http.response.body", "body": data, "more_body": not eof}


class Replay:
    """One event loop, one producer, at most one physical writer. No per-client queue.

    Limit the entire retained prefix, not just individual writes. If it no longer
    fits, invalidate the run explicitly: never skip an event or restart a producer.
    reserve(delta) accounts for retained payload bytes, INCLUDING partial frames;
    negative deltas release the exact reservation. Header metadata is separately
    bounded. While attached, the producer waits for consumption by the ASGI writer
    or detachment; it never waits on the client-reported application cursor.
    """

    def __init__(
        self,
        *,
        reserve: Callable[[int], bool],
        accepted: Callable[[Message], None],
        max_bytes: int = _MAX_BYTES,
        max_events: int = _MAX_EVENTS,
    ) -> None:
        self._reserve = reserve
        self._accepted = accepted
        self._max_bytes = max_bytes
        self._max_events = max_events
        self._bytes = 0
        self._records: list[bytes] = []
        self._partial = bytearray()
        self._sse: SSERecords | None = None
        self._start: Message | None = None
        self._done = self._broken = False
        self._epoch = 0
        self._active: _Attachment | None = None
        self._change = asyncio.Event()
        # Orders ASGI publishes only. No reader, detach, or registry operation
        # ever needs this lock to send/cancel independently.
        self._publish_lock = asyncio.Lock()

    def _wake(self) -> None:
        self._change.set()
        self._change = asyncio.Event()

    def _charge(self, n: int) -> None:
        if n and (self._bytes + n > self._max_bytes or not self._reserve(n)):
            raise ReplayError(410, "replay_unavailable")
        self._bytes += n

    def _release(self, n: int) -> None:
        if n:
            self._reserve(-n)
            self._bytes -= n

    def close(self) -> None:
        """Invalidate, release all retained bytes once, and wake both sides."""
        if self._broken:
            return
        self._broken = True
        self._records.clear()
        self._partial.clear()
        self._sse = None
        self._start = None
        if lease := self._active:
            lease.heartbeat = None
            if lease.writer is not None and lease.writing:
                # The ASGI write may already have emitted a partial header/body.
                # It is too late to send a clean 410 or to let it report success.
                lease.close_aborted = True
                lease.writer.cancel()
        self._release(self._bytes)
        self._wake()

    @property
    def complete(self) -> bool:
        """The canonical EOF is committed, regardless of sockets or producer cleanup."""
        return self._done and not self._broken

    def finish(self) -> None:
        """Producer exited. Only a journalled canonical EOF is a complete result."""
        if not self._done:
            self.close()

    def attach(
        self, after: int, *, initial: bool = False, replace: bool = False
    ) -> int:
        if self._broken:
            raise ReplayError(410, "replay_unavailable")
        if (
            type(after) is not int
            or not 0 <= after <= len(self._records)
            or (after and (initial or self._sse is None))
        ):
            raise ReplayError(400, "invalid_cursor")
        if previous := self._active:
            if not replace:
                raise ReplayError(409, "still_attached")
            previous.replaced = True
            previous.close_aborted = previous.writing
            self.detach(previous.epoch)
        self._epoch += 1
        self._active = _Attachment(self._epoch, after)
        self._wake()
        return self._epoch

    def detach(self, epoch: int) -> None:
        if self._active is not None and self._active.epoch == epoch:
            self._active.stopped.set()
            self._active = None
            self._wake()

    async def _wait(self, lease: _Attachment | None, ready: Callable[[], bool]) -> None:
        while (
            lease is not None
            and lease is self._active
            and not self._broken
            and not ready()
        ):
            await self._change.wait()
        if self._broken:
            raise ReplayError(410, "replay_unavailable")

    async def _heartbeat(self, data: bytes) -> None:
        """Forward transient bytes once; they never occupy a cursor position."""
        lease = self._active
        slot = (data,)
        try:
            if lease:
                lease.heartbeat = slot
                self._wake()
                await self._wait(lease, lambda: lease.heartbeat is not slot)
        finally:
            if lease and lease.heartbeat is slot:
                lease.heartbeat = None
                self._wake()
            if not self._broken:
                self._release(len(data))

    def _append(self, data: bytes, committed: Callable[[Message], None]) -> None:
        if len(self._records) >= self._max_events:
            raise ReplayError(410, "replay_unavailable")
        self._records.append(data)
        committed(_body(data))
        self._wake()

    async def publish(
        self, message: Message, committed: Callable[[Message], None]
    ) -> None:
        """Commit each whole record once, independently of physical delivery."""
        async with self._publish_lock:
            if self._broken or self._done:
                raise ReplayError(410, "replay_unavailable")
            try:
                if message["type"] == "http.response.start":
                    if self._start is not None or message.get("trailers"):
                        raise ReplayError(410, "replay_unavailable")
                    headers: list[tuple[bytes, bytes]] = []
                    header_bytes = 0
                    mime = b""
                    for key, value in message.get("headers", ()):
                        k = key.lower()
                        if k in _SAFE_HEADERS:
                            header_bytes += len(k) + len(value)
                            if (
                                header_bytes > _MAX_HEADER_BYTES
                                or len(headers) >= _MAX_HEADERS
                            ):
                                raise ReplayError(410, "replay_unavailable")
                            headers.append((k, value))
                            if k == b"content-type":
                                mime = value.split(b";", 1)[0].strip().lower()
                    if mime == b"text/event-stream":
                        self._sse = SSERecords(self._max_bytes, self._charge)
                    self._start = {
                        "type": "http.response.start",
                        "status": message["status"],
                        "headers": headers,
                    }
                    committed(self._start)
                    self._wake()
                    lease = self._active
                    if lease:
                        await self._wait(lease, lambda: lease.started)
                    return
                if message["type"] != "http.response.body" or self._start is None:
                    raise ReplayError(410, "replay_unavailable")
                raw = message.get("body", b"")
                # The ASGI caller owns raw, but this coroutine holds it across
                # physical backpressure. Do not copy or hold an oversized chunk.
                if (
                    raw.nbytes if isinstance(raw, memoryview) else len(raw)
                ) > self._max_bytes:
                    raise ReplayError(410, "replay_unavailable")
                data = raw if isinstance(raw, bytes) else bytes(raw)
                final = not message.get("more_body", False)
                if self._sse is not None:
                    for index, record in enumerate(self._sse.feed(data, final=final)):
                        # Bound CPU even for one giant packet of empty records.
                        # Periodic transport comments in separate sends stay free.
                        if index >= self._max_events + 8:
                            raise ReplayError(410, "replay_unavailable")
                        if is_data_record(record):
                            self._append(record, committed)
                            lease = self._active
                            n = len(self._records)
                            if lease and not final:
                                await self._wait(
                                    lease, lambda lease=lease, n=n: lease.after >= n
                                )
                        else:
                            # A standalone id/retry field changes the client
                            # across frames and cannot be dropped on replay.
                            if _STATEFUL_CONTROL.search(record):
                                raise ReplayError(410, "replay_unavailable")
                            await self._heartbeat(record)
                elif data:
                    # Only the gateway's standalone pre-payload JSON heartbeat is
                    # transport, never strip whitespace inside or around the JSON.
                    if not final and not self._partial and data == b" \n":
                        self._charge(len(data))
                        await self._heartbeat(data)
                    else:
                        self._charge(len(data))
                        if final and not self._partial:
                            self._append(data, committed)
                        else:
                            self._partial.extend(data)
                if final:
                    if self._partial:
                        self._append(bytes(self._partial), committed)
                        self._partial.clear()
                    committed(_body(eof=True))
                    self._done = True
                    self._wake()
                    lease = self._active
                    if lease:
                        await self._wait(lease, lambda: lease.completed)
            except ReplayError:
                self.close()
                raise

    async def serve(
        self,
        epoch: int,
        receive: Receive,
        send: Send,
        *,
        origin: str | None,
        send_timeout: float,
        on_disconnect: Callable[[int], None] | None = None,
    ) -> None:
        """Write the requested suffix then follow live, observing only actual sends.

        origin is the attachment's already allowlisted Origin, never the producer's.
        Caller must detach(epoch) in finally; a late detach cannot fence a new lease.
        """
        lease = self._active
        if lease is None or lease.epoch != epoch or lease.writer is not None:
            raise ReplayError(409, "still_attached")

        async def physical(message: Message) -> bool:
            if lease is not self._active or lease.stopped.is_set():
                return False
            lease.writing = True
            try:
                async with asyncio.timeout(send_timeout):
                    await send(message)
            except TimeoutError as exc:
                raise OSError("downstream response send timed out") from exc
            finally:
                lease.writing = False
            if self._broken:
                # A non-cooperative downstream can suppress cancellation.
                # It must never turn a closed journal into accepted delivery.
                raise OSError("incomplete replay")
            if lease is not self._active or lease.stopped.is_set():
                return False
            self._accepted(message)
            return True

        async def write() -> None:
            while lease is self._active and not lease.stopped.is_set():
                if self._broken:
                    if lease.started:
                        # HTTP status cannot be changed and normal EOF would
                        # disguise loss. Abort this socket; next attach gets 410.
                        raise OSError("incomplete replay")
                    raise ReplayError(410, "replay_unavailable")
                if not lease.started and self._start is not None:
                    headers = [
                        *self._start["headers"],
                        (b"cache-control", b"no-store, no-transform"),
                        (b"x-accel-buffering", b"no"),
                        (b"vary", b"Origin"),
                    ]
                    if origin:
                        headers.extend(
                            (
                                (
                                    b"access-control-allow-origin",
                                    origin.encode("latin-1"),
                                ),
                                (b"access-control-allow-credentials", b"true"),
                                (b"access-control-expose-headers", b"X-Request-Id"),
                            )
                        )
                    if not await physical({**self._start, "headers": headers}):
                        return
                    lease.started = True
                elif lease.started and lease.after < len(self._records):
                    # Unary is one complete document, including the final ASGI
                    # boundary; never report payload receipt before HTTP EOF.
                    unary = self._sse is None
                    if not await physical(_body(self._records[lease.after], eof=unary)):
                        return
                    lease.after += 1
                    if unary:
                        lease.completed = True
                        self._wake()
                        return
                elif lease.started and lease.heartbeat is not None:
                    heartbeat = lease.heartbeat
                    if not await physical(_body(heartbeat[0])):
                        return
                    if lease.heartbeat is heartbeat:
                        lease.heartbeat = None
                elif lease.started and self._done:
                    if not await physical(_body(eof=True)):
                        return
                    lease.completed = True
                    self._wake()
                    return
                else:
                    await self._change.wait()
                    continue
                self._wake()

        async def disconnected() -> None:
            while (await receive())["type"] != "http.disconnect":
                pass
            lease.stopped.set()
            if on_disconnect is not None:
                on_disconnect(epoch)

        reader = asyncio.create_task(disconnected())
        writer = asyncio.create_task(write())
        lease.writer = writer
        stopped = asyncio.create_task(lease.stopped.wait())
        tasks = (writer, reader, stopped)
        try:
            done, _ = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
            if lease.replaced and not lease.completed:
                if lease.started or lease.close_aborted:
                    raise OSError("downstream attachment replaced")
                raise ReplayError(409, "attachment_replaced")
            if writer in done:
                if writer.cancelled() and lease.close_aborted:
                    raise OSError("incomplete replay")
                await writer
            elif reader in done:
                await reader
        finally:
            for task in tasks:
                task.cancel()
            with anyio.CancelScope(shield=True):
                await asyncio.gather(*tasks, return_exceptions=True)
