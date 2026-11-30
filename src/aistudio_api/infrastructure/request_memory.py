"""Reserve estimated request working memory on the ASGI event loop."""

from contextvars import ContextVar
from dataclasses import dataclass

from aistudio_api.domain.errors import RequestMemoryLimitExceeded


@dataclass(slots=True)
class RequestMemoryBudget:
    limit: int
    used: int = 0
    rejections: int = 0


@dataclass(slots=True)
class RequestMemory:
    budget: RequestMemoryBudget
    body: int = 0
    response: int = 0
    reserved: int = 0
    closed: bool = False

    def _reserve(self, size: int) -> None:
        if size <= 0 or self.closed:
            return
        if self.budget.used + size > self.budget.limit:
            self.budget.rejections += 1
            raise RequestMemoryLimitExceeded
        self.budget.used += size
        self.reserved += size

    def reserve_body(self, size: int) -> None:
        if size > self.body:
            # ASGI bytes, parsed JSON, and transformed/encoded request data.
            self._reserve((size - self.body) * 4)
            self.body = size

    def add_remote_media(self, size: int) -> None:
        # Download buffers, base64, and the encoded upstream request.
        self._reserve(size * 4)

    def reserve_response(self, size: int) -> None:
        if size > self.response:
            # Retain the high-water reservation through downstream serialization.
            self._reserve((size - self.response) * 4)
            self.response = size

    def add_buffered_output(self, size: int) -> None:
        # Retained deltas and their serialized terminal snapshot can coexist.
        self._reserve(size * 3)

    def close(self) -> None:
        self.budget.used -= self.reserved
        self.reserved = 0
        self.closed = True


current_request_memory: ContextVar[RequestMemory | None] = ContextVar(
    "aistudio_request_memory", default=None
)
