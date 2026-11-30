"""Domain errors for AI Studio interactions."""

from __future__ import annotations

import contextlib
import json


class AistudioError(Exception):
    pass


class AuthError(AistudioError):
    pass


class SessionExpiredError(AuthError):
    """明确被 Google 重定向至登录页（Cookie 真正失效）。"""


class AccountVerificationRequiredError(AuthError):
    """Google requires the account to complete verification before using Gemini API."""


ACCOUNT_VERIFICATION_URL = "https://aistudio.google.com/verify-account"


class UsageLimitExceeded(AistudioError):
    pass


class RequestError(AistudioError):
    def __init__(self, status: int, message: str = ""):
        self.status = status
        self.message = message
        super().__init__(f"HTTP {status}: {message}" if message else f"HTTP {status}")


class TransportError(RuntimeError):
    """Upstream HTTP or WAA proof transport failure before completion."""


class RequestMemoryLimitExceeded(RequestError):
    def __init__(self) -> None:
        super().__init__(503, "Gateway in-flight memory budget exhausted")


class UpstreamResponseSizeExceeded(RequestError):
    def __init__(self) -> None:
        super().__init__(502, "Upstream response exceeds the configured size limit")


GRPC_CODE_TO_HTTP: dict[int, int] = {
    1: 499,  # CANCELLED
    2: 500,  # UNKNOWN
    3: 400,  # INVALID_ARGUMENT
    4: 504,  # DEADLINE_EXCEEDED
    5: 404,  # NOT_FOUND
    6: 409,  # ALREADY_EXISTS
    7: 403,  # PERMISSION_DENIED
    8: 429,  # RESOURCE_EXHAUSTED
    9: 400,  # FAILED_PRECONDITION
    10: 409,  # ABORTED
    11: 400,  # OUT_OF_RANGE
    12: 501,  # UNIMPLEMENTED
    13: 500,  # INTERNAL
    14: 503,  # UNAVAILABLE
    15: 500,  # DATA_LOSS
    16: 401,  # UNAUTHENTICATED
}


def parse_upstream_grpc_error(raw_response: str) -> tuple[int | None, str]:
    """Parse Google JSPB/JSON errors into (gRPC or HTTP code, message)."""
    if not raw_response:
        return None, ""
    text = raw_response.strip()

    normalized = text.removeprefix(")]}'").lstrip()
    if normalized.startswith("[,"):
        normalized = "[null," + normalized[2:]

    with contextlib.suppress(Exception):
        data = json.loads(normalized)
        pending = [data]
        while pending:
            obj = pending.pop()
            if isinstance(obj, list):
                if (
                    len(obj) >= 2
                    and isinstance(obj[0], int)
                    and not isinstance(obj[0], bool)
                    and isinstance(obj[1], str)
                    and obj[1]
                ):
                    return obj[0], obj[1]
                pending.extend(reversed(obj))
            elif isinstance(obj, dict):
                err = obj.get("error")
                if isinstance(err, dict) and "message" in err:
                    code = err.get("code")
                    parsed_code = None
                    if isinstance(code, int) and not isinstance(code, bool):
                        parsed_code = code
                    elif isinstance(code, float) and code.is_integer():
                        parsed_code = int(code)
                    return parsed_code, str(err["message"])

    return None, text


def is_html_payload(text: str, content_type: str = "") -> bool:
    """检测上游响应是否为 HTML 页面（边缘风控拦截页或登录跳转页）。"""
    ct_lower = content_type.lower()
    if "text/html" in ct_lower or "application/xhtml" in ct_lower:
        return True
    head = text.lstrip()[:120].lower()
    return head.startswith(("<!doctype html", "<html"))


def is_login_redirect_payload(text: str) -> bool:
    """检测响应文本是否包含 Google 登录页或欢迎页重定向特征。"""
    lower = text[:2000].lower()
    return (
        "servicelogin" in lower
        or "accounts.google.com/v3/signin" in lower
        or "aistudio.google.com/welcome" in lower
    )


def is_account_verification_required_message(text: str) -> bool:
    """Detect Google's 403 account-verification gate message."""
    if not text:
        return False
    lower = text.lower()
    return (
        "aistudio.google.com/verify-account" in lower
        or "gemini-api/docs/verification" in lower
        or "account must be verified" in lower
        or ("verify your account" in lower and "gemini" in lower)
    )


def is_account_verification_required(exc: Exception) -> bool:
    """Return True if an exception indicates the serving account requires verification."""
    return isinstance(exc, AccountVerificationRequiredError) or (
        isinstance(exc, AuthError)
        and is_account_verification_required_message(str(exc))
    )


def classify_error(
    status: int, body: str, content_type: str = ""
) -> AistudioError | TransportError:
    if is_login_redirect_payload(body):
        return SessionExpiredError("登录态已失效: 被重定向至 Google 登录页")
    grpc_code, msg = parse_upstream_grpc_error(body)
    return _classify_parsed_error(status, body, content_type, grpc_code, msg)


def classify_generation_html_error(status: int, body: str) -> RequestError | None:
    """An actual HTTP failure is not a broken transport. Never echo its page."""
    if 400 <= status <= 599 and status not in (401, 403, 429) and is_html_payload(body):
        return RequestError(status, "上游返回 HTML 错误页")
    return None


def classify_generation_error(status: int, body: str) -> AistudioError | TransportError:
    """Classify a generation response on paths that already recognize login pages."""
    page = classify_generation_html_error(status, body)
    if page is not None and not is_login_redirect_payload(body):
        return page
    return classify_error(status, body)


def classify_standalone_error(body: str) -> AistudioError | TransportError | None:
    """A success-status generation may contain a complete Google error instead.

    Never look for a code/message pair inside generated Parts, meters, or an
    arbitrary wrapper. The caller checks for login/HTML and parses the normal
    response first; do not use the tolerant non-200 error parser here.
    """
    text = body.lstrip().removeprefix(")]}'").lstrip()
    if not text.startswith(("{", "[")):
        return None
    try:
        root = json.loads(text)
    except (ValueError, RecursionError):
        return None
    if (
        isinstance(root, dict)
        and len(root) == 1
        and isinstance(error := root.get("error"), dict)
    ):
        code, msg = error.get("code"), error.get("message")
    elif (
        isinstance(root, list)
        and len(root) == 2
        and root[0] is None
        and isinstance(pair := root[1], list)
        and len(pair) == 2
    ):
        code, msg = pair
    else:
        return None
    if (
        type(code) is int
        and (400 <= code <= 599 or (code in GRPC_CODE_TO_HTTP and code != 2))
        and isinstance(msg, str)
        and msg.strip()
    ):
        return _classify_parsed_error(200, body, "", code, msg)
    return None


def _classify_parsed_error(
    status: int, body: str, content_type: str, grpc_code: int | None, msg: str
) -> AistudioError | TransportError:
    clean_msg = msg or body[:200]
    if grpc_code in (8, 429) or status == 429:
        return UsageLimitExceeded(f"配额耗尽: {clean_msg}")
    if grpc_code in (16, 401) or status == 401:
        return SessionExpiredError(f"认证失效 (HTTP 401): {clean_msg}")
    if grpc_code in (7, 403) or status == 403:
        if is_account_verification_required_message(clean_msg):
            return AccountVerificationRequiredError(
                f"账号待验证 (HTTP 403): {clean_msg}"
            )
        return AuthError(f"权限被拒绝 (HTTP 403): {clean_msg}")
    if is_html_payload(body, content_type):
        return TransportError(f"上游返回 HTML 错误页 (HTTP {status})")
    effective_status = status
    if grpc_code is not None:
        effective_status = GRPC_CODE_TO_HTTP.get(
            grpc_code, grpc_code if 400 <= grpc_code <= 599 else status
        )
    return RequestError(effective_status, clean_msg)


def is_transient_rpc_error(exc: Exception) -> bool:
    """识别 Google 上游偶发且完全随机的 RPC 路由 404 (Ambiguous request for service)。"""
    if isinstance(exc, RequestError) and exc.status == 404:
        err = str(exc).lower()
        return "ambiguous request for service" in err and "generatecontent" in err
    return False


def is_corrupted_thought_signature(exc: Exception) -> bool:
    if not isinstance(exc, RequestError) or exc.status != 400:
        return False
    _, message = parse_upstream_grpc_error(exc.message)
    return message.strip().rstrip(".").casefold() == "corrupted thought signature"


def is_transport_error(exc: Exception) -> bool:
    """识别由于传输中断、签名超时或连接异常引起的网关传输故障。"""
    if isinstance(exc, TransportError):
        return True
    if isinstance(exc, (RuntimeError, TimeoutError)):
        err = str(exc).lower()
        return any(
            k in err
            for k in (
                "timeout",
                "closed",
                "aborted",
                "snapshot",
                "connection",
            )
        )
    return False


def is_retryable_upstream_error(exc: Exception) -> bool:
    """Transient transport failures and explicit gateway/service timeouts.

    Permission, quota and invalid requests retain their own recovery policies.
    """
    if isinstance(exc, (RequestMemoryLimitExceeded, UpstreamResponseSizeExceeded)):
        return False
    return is_transport_error(exc) or (
        isinstance(exc, RequestError) and exc.status in (502, 503, 504)
    )
