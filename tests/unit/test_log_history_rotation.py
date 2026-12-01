"""Concurrency boundaries for the persistent archive, not the live log stream."""

from __future__ import annotations

import logging
import os
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from pathlib import Path
from threading import Event
from typing import cast

import pytest

from aistudio_api.infrastructure.utils import log_files


def _writer_available(handler: log_files.PrivateRotatingHandler) -> bool:
    lock = handler.lock
    assert lock is not None
    if not lock.acquire(blocking=False):
        return False
    lock.release()
    return True


@pytest.mark.skipif(os.name != "posix", reason="requires POSIX open-file rename")
def test_history_opens_one_generation_but_does_not_block_writer_during_decode(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    target = tmp_path / "runtime.jsonl"
    monkeypatch.setattr(log_files, "log_directory", lambda: tmp_path)
    oldest_open, open_rest, contended_or_written = Event(), Event(), Event()
    decoding, decode_rest = Event(), Event()
    opened = []
    path_open = Path.open
    decode = log_files._decode_log_line

    def gated_open(path, *args, **kwargs):
        stream = path_open(path, *args, **kwargs)
        if args == ("rb",) and path.parent == tmp_path:
            opened.append(stream)
            if path.name == "runtime.jsonl.2":
                oldest_open.set()
                if not open_rest.wait(10):
                    stream.close()
                    pytest.fail("history did not finish opening the archive")
        return stream

    def gated_decode(decoder, line):
        if not decoding.is_set():
            decoding.set()
            assert decode_rest.wait(10)
        return decode(decoder, line)

    def history() -> str:
        result = log_files.read_log_history(order="asc")
        rows = cast(list[dict[str, str]], result["items"])
        assert result["total"] == len(rows)
        return "".join(row["message"] for row in rows)

    # One row fits per file. Each ordinary logger write after A rolls once.
    with closing(
        log_files.PrivateRotatingHandler(target, maxBytes=24, backupCount=5)
    ) as handler:
        monkeypatch.setattr(log_files, "_file_handler", handler)
        writer = logging.Logger("history-test", logging.INFO)
        writer.addHandler(handler)
        handler.setFormatter(logging.Formatter('{"message":"%(message)s"}'))
        for label in "ABC":
            writer.info(label)
        assert history() == "ABC"

        def append_d():
            # If the writer can enter, finish rollover *between* the opens.
            # Otherwise release the reader as soon as its lock blocks the writer.
            if not _writer_available(handler):
                contended_or_written.set()
            writer.info("D")
            contended_or_written.set()

        with monkeypatch.context() as patch, ThreadPoolExecutor(max_workers=2) as pool:
            patch.setattr(Path, "open", gated_open)
            patch.setattr(log_files, "_decode_log_line", gated_decode)
            query = pool.submit(history)
            try:
                assert oldest_open.wait(10)
                append = pool.submit(append_d)
                assert contended_or_written.wait(10)
                open_rest.set()
                assert decoding.wait(10)
                append.result(timeout=10)
                assert _writer_available(handler)
            finally:
                open_rest.set()
                decode_rest.set()
            during = query.result(timeout=10)

        assert len(opened) == 3 and all(stream.closed for stream in opened)
        assert history() == "ABCD"
        assert during == "ABC"


@pytest.mark.parametrize("same_writer", [True, False])
def test_history_open_error_releases_writer_and_closes_prior_descriptors(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, same_writer: bool
) -> None:
    target = tmp_path / "runtime.jsonl"
    target.touch()
    (tmp_path / "runtime.jsonl.1").touch()
    monkeypatch.setattr(log_files, "log_directory", lambda: tmp_path)
    path_open = Path.open
    opened = []

    def fail_current(path, *args, **kwargs):
        if path == target:
            raise PermissionError("archive read denied")
        stream = path_open(path, *args, **kwargs)
        opened.append(stream)
        return stream

    with (
        closing(
            log_files.PrivateRotatingHandler(
                target if same_writer else tmp_path / "other.jsonl"
            )
        ) as handler,
        ThreadPoolExecutor(max_workers=1) as pool,
    ):
        monkeypatch.setattr(log_files, "_file_handler", handler)
        monkeypatch.setattr(Path, "open", fail_current)
        if same_writer:
            with pytest.raises(PermissionError, match="archive read denied"):
                log_files.read_log_history()
            assert pool.submit(_writer_available, handler).result(timeout=10)
        else:
            handler.acquire()  # An unrelated busy writer must not block this read.
            try:
                with pytest.raises(PermissionError, match="archive read denied"):
                    pool.submit(log_files.read_log_history).result(timeout=10)
            finally:
                handler.release()
        assert len(opened) == 1 and opened[0].closed
