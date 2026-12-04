"""Raw Chat SSE reconnect example, not a stock SDK retry mechanism.

From an environment with this project installed, set AISTUDIO_API_KEY and run:
    python scripts/examples/reconnect_chat.py gemini-3.8-flash "Hello"

Set AISTUDIO_BASE_URL to override http://127.0.0.1:8000. This intentionally
uses exactly one generation POST. On a transport break it attaches to that
same operation; a missing/expired run fails rather than starting another.
Keep complete records in one parser/application, not in fresh SDK streams.
Persistent consumers must checkpoint and deduplicate side effects themselves;
neither a socket send nor this in-memory cursor provides exactly-once effects.
"""

from __future__ import annotations

import argparse
import asyncio
import os
import sys
import uuid
from collections.abc import Callable
from contextlib import suppress

import httpx

from aistudio_api.api.request_replay import ReplayError, SSERecords, is_data_record

ATTACH_PATH = "/v1/request-resume"
_TRANSPORT_BREAKS = (
    httpx.ConnectError,
    httpx.ConnectTimeout,
    httpx.ReadError,
    httpx.ReadTimeout,
    httpx.RemoteProtocolError,
    httpx.WriteError,
    httpx.WriteTimeout,
)


async def chat(
    client: httpx.AsyncClient,
    *,
    credential: str,
    model: str,
    prompt: str,
    deliver: Callable[[bytes], None],
    attach_seconds: float = 10.0,
) -> None:
    """Deliver complete SSE records; attach_seconds bounds outages, not healthy reads.

    A new successfully consumed record resets the outage budget. A header-only
    connection does not. Callbacks commit synchronously or fail the operation.
    """
    headers = {
        "Authorization": f"Bearer {credential}",
        "X-AIStudio-Run-Key": str(uuid.uuid4()),
    }
    cursor = 0
    request_id: str | None = None
    terminal = False
    outage_deadline: float | None = None
    replace = False

    async def read_once(*, create: bool) -> None:
        nonlocal cursor, request_id, terminal, outage_deadline, replace
        if create:
            wire = client.stream(
                "POST",
                "/v1/chat/completions",
                headers=headers,
                json={
                    "model": model,
                    "messages": [{"role": "user", "content": prompt}],
                    "stream": True,
                },
                follow_redirects=False,
            )
        else:
            params = {"after": str(cursor)}
            if replace:
                params["replace"] = "1"
            wire = client.stream(
                "GET",
                ATTACH_PATH,
                headers=headers,
                params=params,
                follow_redirects=False,
            )
        async with (
            asyncio.timeout_at(None if create else outage_deadline) as handshake,
            wire as response,
        ):
            if (
                not create
                and response.status_code == 409
                and "X-Request-Id" not in response.headers
            ):
                await response.aread()
                code = response.json().get("error", {}).get("code")
                if code == "still_attached":
                    replace = True
                if code in {"still_attached", "run_pending"}:
                    raise _RetryAttach
            response.raise_for_status()
            replace = False
            actual = response.headers.get("X-Request-Id")
            if not actual or (request_id is not None and actual != request_id):
                raise RuntimeError("Resume did not return the same gateway request")
            request_id = actual
            mime = response.headers.get("content-type", "").split(";", 1)[0].strip()
            if mime.lower() != "text/event-stream":
                raise RuntimeError("The gateway did not return a Chat event stream")
            handshake.reschedule(None)
            # A fresh wire parser discards any partial frame from the old socket.
            # The consumer and its state stay the same.
            parser = SSERecords()

            def accept(raw: bytes) -> None:
                nonlocal cursor, terminal, outage_deadline
                if is_data_record(raw):
                    try:
                        deliver(raw)
                    except Exception as exc:
                        # Even an HTTP error from application code is not an
                        # interruption of this gateway's transport.
                        raise RuntimeError(
                            "The record consumer did not complete"
                        ) from exc
                    cursor += 1
                    # This gateway emits Chat's terminal error as a compact,
                    # top-level object. Do not mistake nested tool data for it.
                    if raw.startswith(b'data: {"error":{'):
                        raise RuntimeError("The gateway returned a terminal Chat error")
                    outage_deadline = None
                    terminal = b"data: [DONE]" in raw.splitlines()

            async for chunk in response.aiter_bytes():
                for raw in parser.feed(chunk):
                    accept(raw)
                    if terminal:
                        return
            try:
                final_records = list(parser.feed(b"", final=True))
            except ReplayError as exc:
                raise _RetryAttach from exc
            for raw in final_records:
                accept(raw)
                if terminal:
                    return
            raise _RetryAttach("Chat stream ended without its [DONE] record")

    # The first POST is deliberately outside the reconnect time budget.
    # Losing the connection does not tell us whether the run was admitted.
    loop = asyncio.get_running_loop()
    create = True
    delay = 0.05
    try:
        while True:
            try:
                if outage_deadline is not None and loop.time() >= outage_deadline:
                    raise TimeoutError("Reconnect window elapsed")
                await read_once(create=create)
                return
            except (*_TRANSPORT_BREAKS, _RetryAttach):
                if terminal:  # an error on the close after the callback is irrelevant
                    return
                if outage_deadline is None:
                    outage_deadline = loop.time() + attach_seconds
                    delay = 0.05
                else:
                    async with asyncio.timeout_at(outage_deadline):
                        await asyncio.sleep(delay)
                    delay = min(delay * 2, 0.5)
                create = False
    except asyncio.CancelledError:
        # Deliberate cancellation (including Ctrl+C) ends the logical run.
        if not terminal:
            with suppress(httpx.HTTPError, TimeoutError):
                async with asyncio.timeout(2):
                    await client.delete(
                        ATTACH_PATH, headers=headers, follow_redirects=False
                    )
        raise


class _RetryAttach(Exception):
    pass


async def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("model")
    parser.add_argument("prompt")
    args = parser.parse_args()
    credential = os.environ.get("AISTUDIO_API_KEY")
    if not credential:
        parser.error("set AISTUDIO_API_KEY to a configured gateway API key")

    def print_record(raw: bytes) -> None:
        sys.stdout.buffer.write(raw)
        sys.stdout.buffer.flush()

    async with httpx.AsyncClient(
        base_url=os.environ.get("AISTUDIO_BASE_URL", "http://127.0.0.1:8000"),
        timeout=30.0,
        trust_env=False,
    ) as client:
        try:
            await chat(
                client,
                credential=credential,
                model=args.model,
                prompt=args.prompt,
                deliver=print_record,
            )
        except httpx.HTTPStatusError as exc:
            parser.exit(
                1,
                f"Gateway returned HTTP {exc.response.status_code}; no new request started.\n",
            )
        except (ReplayError, RuntimeError, TimeoutError) as exc:
            parser.exit(1, f"{exc}; no new request started.\n")


if __name__ == "__main__":
    asyncio.run(main())
