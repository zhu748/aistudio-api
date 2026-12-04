"""Shared utility helpers."""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import re
import time
from collections.abc import Iterable
from pathlib import Path
from typing import TypeVar

import anyio

# 代理 URI 里的 userinfo（``scheme://user:pass@host``）。日志与诊断展示
# 一律走这里遮蔽；原先 proxy_bridge 与 gateway/transport 各写一份同样的
# 正则，改一处漏一处就是凭据明文进日志。
_PROXY_USERINFO = re.compile(r"//[^@/]+@")
_T = TypeVar("_T")


def _safe_int(value: object, default: int) -> int:
    """按整数文本解析；布尔值、None 和无效文本回退，不截断浮点数。"""
    if isinstance(value, bool) or value is None:
        return default
    try:
        return int(str(value))
    except (TypeError, ValueError):
        return default


def mask_proxy_userinfo(uri: str) -> str:
    """遮蔽代理 URI 中的账号密码（日志 / 诊断展示用）。"""
    return _PROXY_USERINFO.sub("//***@", uri)


def sync_directory(path: Path) -> None:
    """Best-effort directory sync after publishing an atomic replacement."""
    with contextlib.suppress(OSError):
        fd = os.open(path, os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


async def drain_finalizer(
    future: asyncio.Future[_T],
) -> asyncio.CancelledError | None:
    """Join owned teardown work; return host cancellation for the caller to re-raise."""
    try:
        await asyncio.shield(future)
    except asyncio.CancelledError as exc:
        # Shield the worker from both level cancellation and repeated Task.cancel().
        with anyio.CancelScope(shield=True):
            while not future.done():
                try:
                    await asyncio.shield(future)
                except asyncio.CancelledError:
                    continue
            future.result()
        return exc
    return None


def _atomic_write_text(
    target_path: Path, text: str | Iterable[str], *, private: bool = False
) -> None:
    """把 text 写入 target_path：先写同目录唯一临时文件，再原子替换。

    持久化保证（3.13）：写后 fsync 文件内容再 rename，rename 后 fsync
    父目录——掉电/系统崩溃时不会产生零字节目标文件或改名回滚，波及
    全部账号凭据与注册表的写入路径均由此受益。
    private=True 时临时文件与目标文件都收紧为 0600（仅属主可读写），
    避免多用户主机上 auth.json/meta.json 按 umask 默认全局可读。
    """
    target_path.parent.mkdir(parents=True, exist_ok=True)
    tmp_path = target_path.with_suffix(f".tmp.{os.getpid()}_{time.time_ns()}")
    if private:
        tmp_path.touch(mode=0o600, exist_ok=False)
    try:
        with tmp_path.open("w", encoding="utf-8") as f:
            if isinstance(text, str):
                f.write(text)
            else:
                f.writelines(text)
            f.flush()
            os.fsync(f.fileno())
        if private:
            with contextlib.suppress(OSError):
                tmp_path.chmod(0o600)
        tmp_path.replace(target_path)
        if private:
            with contextlib.suppress(OSError):
                target_path.chmod(0o600)
        sync_directory(target_path.parent)
    except Exception:
        if tmp_path.exists():
            with contextlib.suppress(OSError):
                tmp_path.unlink()
        raise


def cleanup_stale_tmp_files(directory: Path, *, pattern: str = "*.tmp.*") -> int:
    """清扫残留的原子写临时文件（SIGKILL 窗口遗留，可能含完整凭据）。

    仅删除与目标文件同目录、匹配 pattern 且修改时间超过 1 小时的临时文件，
    避免误删并发写入中的文件。返回删除数量。
    """
    removed = 0
    now = time.time()
    if not directory.is_dir():
        return 0
    for p in directory.glob(pattern):
        try:
            if now - p.stat().st_mtime > 3600:
                p.unlink(missing_ok=True)
                removed += 1
        except OSError:
            continue
    return removed


def atomic_write_json(
    path: Path | str, data: object, *, compact: bool = False, private: bool = False
) -> None:
    """原子写入 JSON 文件（写唯一临时文件后原子替换，防止写穿或损坏）。"""
    # 用 absolute() 而非 resolve()：Windows 上 resolve() 会逐段做符号链接与
    # 大小写归一化，实测约 100µs/次，而落盘是最频繁的写路径之一。
    serialized = (
        json.dumps(data, ensure_ascii=False, separators=(",", ":"))
        if compact
        else json.dumps(data, ensure_ascii=False, indent=2)
    )
    _atomic_write_text(Path(path).absolute(), serialized, private=private)


def atomic_write_text(
    path: Path | str, text: str | Iterable[str], *, private: bool = False
) -> None:
    """原子写入文本文件（写唯一临时文件后原子替换，防止写穿或残留半截配置）。"""
    _atomic_write_text(Path(path).absolute(), text, private=private)


_OUTER_JSON_DECODER = json.JSONDecoder()
_NON_WHITESPACE = re.compile(r"\S")
_OUTER_JSON_LINES = re.compile(r"[^\n]+")


def _complete_outer_document(raw: str, start: int) -> list[object] | None:
    value, end = _OUTER_JSON_DECODER.raw_decode(raw, start)
    if end == len(raw) or _NON_WHITESPACE.search(raw, end) is None:
        return [value]
    # Release the partial decode before retrying line-by-line.
    return None


def _read_outer_frame(raw: str, start: int) -> list[object] | None:
    # Like json.loads -> JSONDecoder.decode, keep two calls above raw_decode:
    # the stdlib scanner's recursion limit can depend on Python frame depth.
    try:
        return _complete_outer_document(raw, start)
    except json.JSONDecodeError:
        return None


def extract_outer_json(raw: str) -> list[object]:
    # Match str.strip()/lstrip() whitespace, not just JSON's four separators.
    first = _NON_WHITESPACE.search(raw)
    if first is None:
        return []
    start = first.start()
    if raw.startswith(")]}'", start):
        first = _NON_WHITESPACE.search(raw, start + 4)
        if first is None:
            return []
        start = first.start()

    document = _read_outer_frame(raw, start)
    if document is not None:
        return document

    # Recover one LF-delimited record at a time from the original buffer.
    results = []
    for match in _OUTER_JSON_LINES.finditer(raw, start):
        line = match[0].strip()
        if not line:
            continue
        try:
            results.append(json.loads(line))
        except json.JSONDecodeError:
            continue
    return results


def mask_email(email: str | None) -> str:
    """对邮箱进行脱敏（如 user123@gmail.com -> u***3@gmail.com）。"""
    if not email or "@" not in email:
        return str(email or "")
    name, _, domain = email.partition("@")
    masked_name = name[0] + "***" if len(name) <= 2 else name[0] + "***" + name[-1]
    return f"{masked_name}@{domain}"
