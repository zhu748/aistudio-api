"""One process, one logical producer, one physical subscriber, bounded replay.

The socket owns only its attachment. Model admission, request memory, the original
deadline, upstream retries and final history all remain in the producer task.
"""

from __future__ import annotations

import asyncio
import contextvars
import hashlib
import hmac
import re
import secrets
import time
from collections import Counter, OrderedDict
from collections.abc import Awaitable, Callable, Coroutine
from typing import TYPE_CHECKING, Any

from fastapi import HTTPException, Request
from starlette.responses import JSONResponse, Response
from starlette.types import Message, Receive, Scope, Send

from aistudio_api import config
from aistudio_api.infrastructure.request_history import request_history
from aistudio_api.infrastructure.utils.common import drain_finalizer
from aistudio_api.infrastructure.utils.logger import get_logger

from .dependencies import authenticated_api_key
from .request_replay import Replay, ReplayError

if TYPE_CHECKING:
    from aistudio_api.infrastructure.request_context import RequestContext

logger = get_logger("request_resume")
RUN_HEADER = b"x-aistudio-run-key"
ATTACH_PATH = "/v1/request-resume"
_UUID4 = re.compile(
    rb"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"
)
_ATTACH_BODY_MESSAGES = 16
_COMPAT = frozenset({"/v1/chat/completions", "/v1/messages", "/v1/responses"})
# Only the subscriber's *real* socket is subject to the per-write timeout.
managed_send: contextvars.ContextVar[bool] = contextvars.ContextVar(
    "resume_managed_send", default=False
)
Identity = tuple[bytes, bytes]
Producer = Callable[["Run", Receive], Awaitable[None]]


def generation_path(path: str) -> bool:
    return path in _COMPAT or (
        path.startswith("/v1beta/")
        and path.endswith((":generateContent", ":streamGenerateContent"))
    )


def activate_resume(request: Request) -> None:
    """Permit reattachment through potentially slow generation preparation."""
    run = getattr(request.state, "resume_run", None)
    if run is not None:
        run.activated = True


def reject_resume(request: Request) -> None:
    """A preparation validator rejected the request; do not retain its response."""
    run = getattr(request.state, "resume_run", None)
    if run is not None:
        run.activated = False


async def _empty_attachment_body(receive: Receive) -> bool:
    # ASGI accepts more than one empty request message even when HTTP carries
    # no body (e.g. HTTPX). Cap messages as well as time: receive may not yield.
    async with asyncio.timeout(config.settings.stream_send_timeout):
        for _ in range(_ATTACH_BODY_MESSAGES):
            message = await receive()
            if message["type"] == "http.disconnect":
                return False
            if message["type"] != "http.request" or message.get("body"):
                raise ReplayError(400, "attach_has_body")
            if not message.get("more_body", False):
                return True
    raise ReplayError(400, "attach_body_fragment_limit")


def allowed_origin(request: Request) -> str | None:
    # Preserve the /v1/ allowlist boundary. Native Gemini cross-origin POSTs
    # are not advertised; server/fetch clients may still attach same-origin.
    origin = request.headers.get("origin")
    if origin and request.scope["path"].startswith("/v1/"):
        from .app import _allowed_cors_origins

        if origin in _allowed_cors_origins():
            return origin
    return None


async def _error(
    scope: Scope,
    receive: Receive,
    send: Send,
    status: int,
    code: str,
    headers: dict[str, str] | None = None,
) -> None:
    await _control_reply(
        scope,
        receive,
        send,
        JSONResponse(
            {"error": {"code": code, "message": code.replace("_", " ")}},
            status_code=status,
            headers=headers,
        ),
    )


async def _control_reply(
    scope: Scope, receive: Receive, send: Send, response: Response
) -> None:
    response.headers["Cache-Control"] = "no-store"
    if origin := allowed_origin(Request(scope)):
        response.headers.update(
            {
                "Access-Control-Allow-Origin": origin,
                "Access-Control-Allow-Credentials": "true",
                "Vary": "Origin",
            }
        )
    try:
        async with asyncio.timeout(config.settings.stream_send_timeout):
            await response(scope, receive, send)
    except (TimeoutError, OSError):
        # No admitted producer is associated with an error response.
        return


class Upload:
    """The producer alone reads the real receive channel until the last body.

    Hand off the read direction, not a copy of the input. The original socket
    can then disappear without remaining reachable from a detached producer.
    """

    def __init__(self, source: Receive, run: Run):
        self.source: Receive | None = source
        self.run = run
        self.complete = asyncio.Event()
        self.disconnected = False

    async def read(self) -> Message:
        if self.source is None:
            # Starlette's 2.3 listener must not cancel model work when a
            # physical attachment leaves. The producer owns its shutdown.
            return await asyncio.Future()
        message = await self.source()
        if message["type"] == "http.disconnect" or not message.get("more_body", False):
            self.source = None
            self.disconnected = message["type"] == "http.disconnect"
            self.run.upload_complete = not self.disconnected
            self.complete.set()
        return message


class Run:
    def __init__(self, registry: ResumeRegistry, key: Identity, grace: int, path: str):
        self.registry, self.key, self.grace, self.path = registry, key, grace, path
        self.activated = False
        self.upload_complete = False
        self.closed = False
        self.cancel_reason = ""
        self.finished = False
        timeout = config.settings.request_timeout
        self.deadline = asyncio.get_running_loop().time() + timeout if timeout else None
        self.started = time.perf_counter()
        self.expires: float | None = None
        self.timer: asyncio.TimerHandle | None = None
        self.task: asyncio.Task[None] | None = None
        self.epoch: int | None = None
        self.first_byte_ms: float | None = None
        self.status = 0
        self.is_stream = False
        self.delivered = False
        self.context: RequestContext | None = None
        self.request_id = ""
        self.production_result = ""
        self.produced = False
        self.recorded: tuple[int, float | None, str] | None = None
        self.history_ready = False
        self.history_job: asyncio.Task[None] | None = None
        self.replay = Replay(reserve=self._reserve, accepted=self.accepted)

    def _reserve(self, delta: int) -> bool:
        return self.registry.reserve_bytes(self.key[0], delta)

    def accepted(self, message: Message) -> None:
        """Physical ASGI accepts only. Replay and client cursor never attest receipt."""
        # Retirement is the logical fence, independently of whether a
        # physical writer observes its cancellation promptly.
        if self.closed or self.registry.closed:
            return

        from .request_middleware import _is_terminal_event

        if message["type"] == "http.response.start":
            if not self.status:
                self.status = message["status"]
            self.is_stream = b"text/event-stream" in dict(
                message.get("headers", ())
            ).get(b"content-type", b"")
        elif message["type"] == "http.response.body" and (
            body := message.get("body", b"")
        ):
            if self.first_byte_ms is None:
                self.first_byte_ms = round(
                    (time.perf_counter() - self.started) * 1000, 2
                )
            # Replay serves a complete unary JSON document or complete raw SSE
            # records. An empty EOF at a caller-supplied cursor is NOT receipt.
            if not self.delivered:
                self.delivered = (
                    _is_terminal_event(self.path, body)
                    if self.is_stream
                    else not message.get("more_body", False) and not body.isspace()
                )
        if self.context is not None:
            self.context.status_code = self.status
            self.context.first_byte_ms = self.first_byte_ms
        self.reconcile()

    def _receipt(self) -> tuple[int, float | None, str]:
        state = (
            "delivered"
            if self.delivered
            else "expired"
            if self.closed
            else "awaiting_delivery"
            if self.produced
            else "not_delivered"
        )
        return self.status, self.first_byte_ms, state

    def prepare_record(
        self, request_id: str, production_result: str, *, produced: bool
    ) -> dict[str, object]:
        self.produced, self.production_result = produced, production_result
        self.request_id = request_id
        self.recorded = self._receipt()
        status, first, state = self.recorded
        return {
            "producer_result": production_result,
            "delivery_state": state,
            "status_code": status,
            "first_byte_ms": first,
            "result": self._result(state),
        }

    def _result(self, state: str) -> str:
        if state == "awaiting_delivery":
            return state
        if state == "expired" and (
            self.produced or self.production_result == "success"
        ):
            return "cancelled"
        return self.production_result

    def reconcile(self) -> None:
        # Only a small receipt survives the producer, never its Context, input,
        # dump, output tree or history snapshot. Coalesce slow SQLite updates.
        if (
            not self.history_ready
            or self.history_job is not None
            or self.recorded == self._receipt()
        ):
            return

        async def write() -> None:
            try:
                while self.recorded != self._receipt():
                    receipt = self._receipt()
                    status, first, state = receipt
                    await asyncio.to_thread(
                        request_history().update_delivery,
                        self.request_id,
                        self._result(state),
                        status,
                        first,
                        state,
                    )
                    self.recorded = receipt
            except Exception:
                logger.exception("Failed to update reconnect delivery receipt")
            finally:
                self.history_job = None

        self.history_job = self.registry.background(write())

    def unschedule(self) -> None:
        if self.timer is not None:
            self.timer.cancel()
            self.timer = None
        self.expires = None

    def schedule(self, deadline: float) -> None:
        self.unschedule()
        self.expires = deadline

        def expire() -> None:
            if self.expires == deadline:
                if self.registry.now() >= deadline:
                    self.expire()
                else:  # loop may dispatch a timer up to one clock tick early
                    self.schedule(deadline)

        self.timer = asyncio.get_running_loop().call_later(
            max(0, deadline - self.registry.now()),
            expire,
            context=contextvars.Context(),
        )

    def expire(self) -> None:
        self.registry.retire(self, "Reconnect grace period elapsed")

    def attach(
        self, after: int, *, initial: bool = False, replace: bool = False
    ) -> int:
        if not initial and not self.activated:
            raise ReplayError(404, "run_not_found")
        if self.closed or (
            self.expires is not None and self.registry.now() >= self.expires
        ):
            self.expire()
            raise ReplayError(410, "run_expired")
        epoch = self.replay.attach(after, initial=initial, replace=replace)
        # A completed run has a fixed result TTL, not a polling lease.
        if not (self.finished or self.replay.complete):
            self.unschedule()
        self.epoch = epoch
        return epoch

    def detach(self, epoch: int) -> None:
        if self.epoch != epoch:
            return
        self.replay.detach(epoch)
        self.epoch = None
        # The retirement path owns the final expired receipt. A late
        # physical detach cannot retry its SQLite update after shutdown.
        if self.closed or self.registry.closed:
            return
        if not self.activated and not self.upload_complete:
            self.registry.retire(self)
        elif not self.grace and not self.replay.complete:
            self.expire()
        elif self.expires is None:
            self.schedule(self.registry.now() + self.grace)
        self.reconcile()


class ResumeRegistry:
    """Loop-confined registry. No lock is held across a socket or database await."""

    def __init__(
        self,
        *,
        now: Callable[[], float] = time.monotonic,
        max_runs: int = 32,
        owner_runs: int = 8,
        max_bytes: int = 32 << 20,
        owner_bytes: int = 8 << 20,
    ):
        self.now, self.max_runs, self.owner_runs = now, max_runs, owner_runs
        self.max_bytes, self.owner_bytes = max_bytes, owner_bytes
        self.secret = secrets.token_bytes(32)
        self.runs: dict[Identity, Run] = {}
        self.tombstones: OrderedDict[Identity, float] = OrderedDict()
        self.bytes = 0
        self.owner_usage: Counter[bytes] = Counter()
        self.tasks: set[asyncio.Task[None]] = set()
        self.checks: Counter[bytes] = Counter()
        self.closed = False

    def reserve_bytes(self, owner: bytes, delta: int) -> bool:
        if delta > 0 and (
            self.bytes + delta > self.max_bytes
            or self.owner_usage[owner] + delta > self.owner_bytes
        ):
            return False
        self.bytes += delta
        self.owner_usage[owner] += delta
        if not self.owner_usage[owner]:
            del self.owner_usage[owner]
        return True

    def background(self, coroutine: Coroutine[Any, Any, None]) -> asyncio.Task[None]:
        task = asyncio.create_task(coroutine, context=contextvars.Context())
        self.tasks.add(task)
        task.add_done_callback(self.tasks.discard, context=contextvars.Context())
        return task

    def retire(self, run: Run, reason: str = "") -> None:
        if run.closed:
            return
        run.closed = True
        if not run.replay.complete:
            run.cancel_reason = reason
        run.unschedule()
        self.runs.pop(run.key, None)
        if run.activated or run.cancel_reason:
            # Bounded negative cache. Unknown/wrong-worker GET never creates a
            # producer; POST is not a permanent distributed idempotency key.
            self.tombstones[run.key] = self.now() + 120
            while len(self.tombstones) > 256:
                self.tombstones.popitem(last=False)
        run.replay.close()
        if run.task is not None and run.task is not asyncio.current_task():
            run.task.cancel()
        run.reconcile()

    async def drain(self) -> None:
        self.closed = True
        for run in tuple(self.runs.values()):
            self.retire(run)
        cancellation = None
        while self.tasks:
            batch = tuple(self.tasks)
            if cancelled := await drain_finalizer(
                asyncio.gather(*batch, return_exceptions=True)
            ):
                cancellation = cancellation or cancelled
            self.tasks.difference_update(batch)
        self.tombstones.clear()
        if cancellation is not None:
            raise cancellation

    def lookup(self, identity: Identity) -> Run | None:
        now = self.now()
        while self.tombstones and next(iter(self.tombstones.values())) <= now:
            self.tombstones.popitem(last=False)
        run = self.runs.get(identity)
        if run is not None and run.expires is not None and now >= run.expires:
            run.expire()
            run = None
        if identity in self.tombstones:
            raise ReplayError(410, "run_expired")
        return run

    def _run_key(self, keys: list[bytes]) -> bytes:
        if len(keys) != 1 or not _UUID4.fullmatch(keys[0]):
            raise ReplayError(400, "invalid_run_key")
        return hmac.digest(self.secret, b"run:" + keys[0], hashlib.sha256)

    async def dispatch(
        self,
        scope: Scope,
        keys: list[bytes],
        receive: Receive,
        send: Send,
        produce: Producer,
    ) -> bool:
        """False selects the legacy path for non-participating requests."""
        request = Request(scope)
        method = scope["method"]
        create = method == "POST"
        grace = None
        try:
            if self.closed:
                raise ReplayError(503, "service_stopping")
            if create:
                grace = await asyncio.to_thread(config.get_disconnect_grace_seconds)
                if grace == 0 and (len(keys) != 1 or not _UUID4.fullmatch(keys[0])):
                    return False
            credential = await asyncio.to_thread(authenticated_api_key, request)
            if credential is None:
                if create and grace == 0:
                    return False
                raise ReplayError(403, "resume_requires_authentication")
            identity = (
                hmac.digest(self.secret, b"owner:" + credential, hashlib.sha256),
                self._run_key(keys),
            )
            del credential, keys
            existing = self.lookup(identity)
            if self.closed:  # authentication may have yielded through shutdown
                raise ReplayError(503, "service_stopping")
            if not create:
                if existing is None or not (
                    existing.activated or existing.upload_complete
                ):
                    raise ReplayError(404, "run_not_found")
                after, replace = "0", False
                if method == "GET":
                    values = request.query_params.getlist("after")
                    after = values[0] if values else "0"
                    if len(values) > 1 or not re.fullmatch(r"0|[1-9][0-9]{0,8}", after):
                        raise ReplayError(400, "invalid_cursor")
                    replacement = request.query_params.getlist("replace")
                    if replacement not in ([], ["1"]):
                        raise ReplayError(400, "invalid_replace")
                    replace = bool(replacement)
                if (
                    request.headers.get("content-length", "0") != "0"
                    or "transfer-encoding" in request.headers
                ):
                    raise ReplayError(400, "attach_has_body")
                owner = identity[0]
                if (
                    sum(self.checks.values()) >= self.max_runs
                    or self.checks[owner] >= self.owner_runs
                ):
                    raise ReplayError(429, "attach_limit")
                self.checks[owner] += 1
                try:
                    has_eof = await _empty_attachment_body(receive)
                except TimeoutError:
                    raise ReplayError(408, "attach_timed_out") from None
                finally:
                    self.checks[owner] -= 1
                    if not self.checks[owner]:
                        del self.checks[owner]
                if not has_eof:
                    return True
                # The control request's body check may have yielded through
                # producer completion, expiry, or a concurrent cancellation.
                if self.lookup(identity) is not existing:
                    raise ReplayError(404, "run_not_found")
                if method == "DELETE":
                    self.retire(existing, "Cancelled by client")
                    await _control_reply(
                        scope, receive, send, Response(status_code=204)
                    )
                    return True
                if not existing.activated:
                    if existing.replay.complete:
                        raise ReplayError(404, "run_not_found")
                    raise ReplayError(409, "run_pending")
                epoch = existing.attach(int(after), replace=replace)
                await self._serve(
                    existing, epoch, receive, send, allowed_origin(request)
                )
                return True
            if existing is not None:
                raise ReplayError(409, "use_attach")
            assert grace is not None
            if (
                len(self.runs) >= self.max_runs
                or len(self.tasks) >= self.max_runs * 2
                or sum(k[0] == identity[0] for k in self.runs) >= self.owner_runs
            ):
                raise ReplayError(429, "resume_limit")
            run = Run(self, identity, grace, scope["path"])
            epoch = run.attach(0, initial=True)
            self.runs[identity] = run
            upload = Upload(receive, run)

            async def monitor() -> Message:
                await upload.complete.wait()
                if upload.disconnected:
                    return {"type": "http.disconnect"}
                return await receive()

            async def drive() -> None:
                token = managed_send.set(True)
                try:
                    await produce(run, upload.read)
                except asyncio.CancelledError:
                    raise
                except ReplayError:
                    # An unrepresentable result cannot be silently truncated.
                    # Replay owns the subscriber's explicit failure/connection abort.
                    pass
                except Exception:
                    logger.exception("Resumable request failed")
                finally:
                    managed_send.reset(token)
                    upload.source = None
                    run.context = None
                    run.finished = True
                    run.task = None
                    run.replay.finish()
                    if not run.activated:
                        # Keep the original error wire through its canonical EOF,
                        # but never retain validation errors for reattachment.
                        self.retire(run)
                    elif not run.closed and run.expires is None:
                        run.schedule(self.now() + run.grace)
                    run.reconcile()

            run.task = self.background(drive())
            await self._serve(run, epoch, monitor, send, allowed_origin(request))
            return True
        except HTTPException as exc:
            if create and grace == 0:
                return False
            await _error(
                scope,
                receive,
                send,
                exc.status_code,
                "authentication_failed",
                dict(exc.headers or {}),
            )
        except ReplayError as exc:
            if method == "DELETE" and exc.code == "run_expired":
                await _control_reply(scope, receive, send, Response(status_code=204))
            else:
                await _error(scope, receive, send, exc.status, exc.code)
        return True

    async def _serve(
        self, run: Run, epoch: int, receive: Receive, send: Send, origin: str | None
    ) -> None:
        try:
            await run.replay.serve(
                epoch,
                receive,
                send,
                origin=origin,
                send_timeout=config.settings.stream_send_timeout,
                on_disconnect=run.detach,
            )
        except asyncio.CancelledError:
            # Host shutdown/cancellation is not a peer asking for grace.
            if run.epoch == epoch:
                self.retire(run)
            raise
        finally:
            run.detach(epoch)
            # Rejected requests have no reusable producer. Finish releasing
            # their admission slot and key after sending their original error.
            if run.task is not None and (
                run.closed or (not run.activated and run.replay.complete)
            ):
                cancelled = await drain_finalizer(
                    asyncio.gather(run.task, return_exceptions=True)
                )
                if cancelled is not None:
                    raise cancelled
