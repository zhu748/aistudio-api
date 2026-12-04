"""SQLite request metadata, bounded retention and parameterized queries."""

from __future__ import annotations

import atexit
import contextlib
import json
import sqlite3
import tempfile
import threading
import time
import weakref
from collections import OrderedDict
from collections.abc import Iterator
from contextlib import contextmanager
from dataclasses import dataclass
from functools import lru_cache
from itertools import chain
from pathlib import Path
from typing import BinaryIO, Literal

from aistudio_api.config import resolve_data_dir, settings
from aistudio_api.infrastructure.request_context import (
    REQUEST_SUMMARY_COLUMNS,
    REQUEST_SUMMARY_FIELDS,
    active_request_snapshot,
)

# 面板"空值"筛选项：与查询列名一一对应，每次 query 都会用到（原先在
# 列循环内重建字典）。
_EMPTY_FILTERS = {
    "model": "__unknown__",
    "account_id": "__unassigned__",
    "key_id": "__anonymous__",
}


@dataclass(frozen=True, slots=True)
class RequestHistoryFilters:
    model: str = ""
    account_id: str = ""
    key_id: str = ""
    result: str = ""
    search: str = ""
    since: float = 0
    until: float = 0
    protocol: str = ""
    retried: bool = False
    min_elapsed_ms: float = 0

    def conditions(self) -> tuple[list[str], list[object]]:
        clauses = ["result != 'running'"]
        params: list[object] = []
        for column, value in (
            ("model", self.model),
            ("account_id", self.account_id),
            ("key_id", self.key_id),
            ("result", self.result),
        ):
            if value:
                if value == _EMPTY_FILTERS.get(column):
                    clauses.append(f"{column} = ''")
                elif column == "result" and value == "failed":
                    clauses.append("result != 'success'")
                elif column == "model":
                    clauses.append("(model = ? OR model = ?)")
                    clean = value.removeprefix("models/")
                    params.extend([clean, "models/" + clean])
                else:
                    clauses.append(f"{column} = ?")
                    params.append(value)
        for operator, value in ((">=", self.since), ("<=", self.until)):
            if value:
                clauses.append(f"started_at {operator} ?")
                params.append(value)
        if self.search:
            term = self.search
            like = "LIKE ?"
            if "%" in term or "_" in term:
                # The UI searches for a substring, not a SQL wildcard pattern.
                term = term.replace("!", "!!").replace("%", "!%").replace("_", "!_")
                like = "LIKE ? ESCAPE '!'"
            clauses.append(
                f"(request_id {like} OR model {like} OR account_id {like} OR "
                f"json_extract(payload, '$.account_name') {like} OR key_id {like})"
            )
            params.extend([f"%{term}%"] * 5)
        if self.protocol:
            clauses.append("json_extract(payload, '$.protocol') = ?")
            params.append(self.protocol)
        if self.retried:
            clauses.append("json_array_length(payload, '$.attempts') > 1")
        if self.min_elapsed_ms:
            clauses.append("json_extract(payload, '$.elapsed_ms') >= ?")
            params.append(self.min_elapsed_ms)
        return clauses, params


@dataclass(frozen=True, slots=True)
class RequestHistoryExport:
    file: BinaryIO
    size: int
    count: int
    total: int


class HistoryExportStopped(Exception):
    """The owner no longer needs this download."""


_EXPORT_PAGE_SIZE = 5000
_SPARSE_EXPORT_LIMIT = 96
_HISTORY_ORDER = " ORDER BY started_at DESC, request_id DESC"
_ORDERED_WINDOW = _HISTORY_ORDER + " LIMIT ? OFFSET ?"
_REQUESTS_TABLE = (
    "requests (request_id TEXT PRIMARY KEY, started_at REAL NOT NULL, "
    "model TEXT NOT NULL, account_id TEXT NOT NULL, key_id TEXT NOT NULL, "
    "result TEXT NOT NULL, status_code INTEGER NOT NULL, payload TEXT NOT NULL)"
)
_FINISHED_ORDER_INDEX = (
    "requests_finished_order ON requests("
    "started_at DESC, request_id DESC) WHERE result != 'running'"
)
_TRIM_SCHEMA_DDL = (
    f"CREATE TABLE {_REQUESTS_TABLE}",
    "CREATE INDEX requests_result ON requests(result)",
    f"CREATE INDEX {_FINISHED_ORDER_INDEX}",
)
_MODEL_EXPORT_SCHEMA_DDL = (
    f"CREATE TABLE {_REQUESTS_TABLE}",
    "CREATE INDEX requests_model ON requests(model)",
    f"CREATE INDEX {_FINISHED_ORDER_INDEX}",
)
_OPTIONS_SCHEMA_DDL = (
    f"CREATE TABLE {_REQUESTS_TABLE}",
    "CREATE INDEX requests_model ON requests(model)",
    "CREATE INDEX requests_key_id ON requests(key_id)",
)
# Count the whole b-tree directly when only a few rows must be excluded.
# Bound the exclusion probe: on dense stores the original predicate can
# use the much smaller finished-order index. IS NULL preserves != semantics
# on pre-existing nullable tables (our schema rules it out).
# Single-value ANALYZE stats can turn equality into a scan on older SQLite.
# The closed range also permits a seek; keep equality for partial or unordered indexes.
_UNFILTERED_COUNT = (
    "SELECT CASE WHEN n < 129 THEN (SELECT COUNT(*) FROM requests) - n "
    "ELSE (SELECT COUNT(*) FROM requests WHERE result != 'running') END "
    "FROM (SELECT COUNT(*) AS n FROM "
    "(SELECT 1 FROM requests WHERE result = 'running' "
    "AND result BETWEEN 'running' AND 'running' "
    "UNION ALL SELECT 1 FROM requests WHERE result IS NULL LIMIT 129))"
)
_SUMMARY_JSON_KEYS = (*REQUEST_SUMMARY_FIELDS, "elapsed_ms", "total_tokens")
_SUMMARY_JSON_PATHS = ", ".join(
    f"'$.{field}'"
    for field in (*REQUEST_SUMMARY_FIELDS, "elapsed_ms", "usage.total_tokens")
)


def _history_projection(summary: bool, prefix: str = "") -> str:
    payload = prefix + "payload"
    if not summary:
        return payload
    columns = ", ".join(prefix + field for field in REQUEST_SUMMARY_COLUMNS)
    return (
        f"{columns}, json_extract({payload}, {_SUMMARY_JSON_PATHS}), "
        f"COALESCE(json_array_length({payload}, '$.attempts'), 0)"
    )


def _sparse_export_rowids(
    cursor: sqlite3.Cursor,
    filters: RequestHistoryFilters,
    clauses: list[str],
    params: list[object],
) -> list[tuple[int]] | None:
    """Return ordered finished rowids, or None to keep the general export plan."""
    if len(clauses) != 2:
        return None
    if filters.model:
        # Legacy tables and same-name, nonstandard indexes retain the exact
        # order (and errors) of the original finished-order scan.
        if not cursor.execute(
            "SELECT COUNT(*) = 3 FROM sqlite_master WHERE tbl_name = 'requests' AND sql IN (?, ?, ?)",
            _MODEL_EXPORT_SCHEMA_DDL,
        ).fetchone()[0]:
            return None
        column = "model"
    elif filters.account_id or filters.key_id:
        column = "account_id" if filters.account_id else "key_id"
    else:
        return None
    # Use the same aliases/empty-value predicates as the download. Include
    # running rows to bound the probe even when no match is finished.
    source = f"FROM requests INDEXED BY requests_{column} WHERE {clauses[1]}"
    n = cursor.execute(
        f"SELECT COUNT(*) FROM (SELECT 1 {source} LIMIT ?)",
        [*params, _SPARSE_EXPORT_LIMIT + 1],
    ).fetchone()[0]
    if n > _SPARSE_EXPORT_LIMIT:
        return None
    if n == 0:
        return []
    order = _HISTORY_ORDER
    if filters.model:
        # Prefer one ordered scan when many finished rows could match. Check
        # for at most 8 * 96 entries in the partial index, without sorting.
        if not cursor.execute(
            "SELECT 1 FROM requests INDEXED BY requests_finished_order "
            "WHERE result != 'running' LIMIT 1 OFFSET ?",
            (8 * n - 1,),
        ).fetchone():
            return None
        # Both model aliases may contain tied NULL request_ids. Match the
        # final (implicit) ascending rowid key of our finished-order index.
        order += ", rowid ASC"
    # Keep payloads out of the sorter, including on older SQLite versions.
    return cursor.execute(
        f"SELECT rowid {source} AND {clauses[0]}" + order, params
    ).fetchall()


def _option_values(
    connection: sqlite3.Connection, column: Literal["model", "key_id"]
) -> list[object]:
    # Keep one snapshot per dimension, as in the original two DISTINCT reads.
    with connection:
        connection.execute("BEGIN DEFERRED")
        if not connection.execute(
            "SELECT COUNT(*) = 3 AND EXISTS(SELECT 1 FROM requests LIMIT 1 OFFSET 127) "
            "FROM sqlite_master WHERE tbl_name = 'requests' AND sql IN (?, ?, ?)",
            _OPTIONS_SCHEMA_DDL,
        ).fetchone()[0]:
            # Preserve the planner's DISTINCT representatives on legacy schemas.
            return [
                row[0]
                for row in connection.execute(
                    f"SELECT DISTINCT {column} FROM requests WHERE {column} != '' ORDER BY {column}"
                )
            ]
        # With the app's BINARY TEXT affinity, every nonempty value (including
        # blobs) sorts after ''. Seek over repeated values instead of scanning them.
        source = f"FROM requests INDEXED BY requests_{column} WHERE {column} > ? ORDER BY {column}"
        prefix: list[tuple[object, ...]] = []
        after: object = ""
        for _ in range(16):
            row = connection.execute(
                f"SELECT {column} {source} LIMIT 1", (after,)
            ).fetchone()
            if row is None:
                return [item[0] for item in prefix]
            prefix.append(row)
            after = row[0]
        # Dense dimensions switch back to one ordered DISTINCT for the tail.
        tail = connection.execute(f"SELECT DISTINCT {column} {source}", (after,))
        return [row[0] for row in chain(prefix, tail)]


def _trim_finished(connection: sqlite3.Connection, keep: int) -> None:
    window, bound = _HISTORY_ORDER + " LIMIT -1 OFFSET ?", keep
    # Near the cap, walking past every retained row to delete a handful
    # dominates the history write. Use the inverse order only when the cheap
    # finished-row count is exact and the table and indexes match our schema.
    if (
        keep >= 1024
        and connection.execute(
            "SELECT COUNT(*) = 3 FROM sqlite_master WHERE tbl_name = 'requests' AND sql IN (?, ?, ?)",
            _TRIM_SCHEMA_DDL,
        ).fetchone()[0]
    ):
        # Our result column is NOT NULL. A closed range seeks the running key
        # even when single-value ANALYZE statistics make equality scan it all.
        excess = connection.execute(
            "SELECT CASE WHEN n < 129 THEN (SELECT COUNT(*) FROM requests) - n - ? END "
            "FROM (SELECT COUNT(*) AS n FROM (SELECT 1 FROM requests "
            "WHERE result >= 'running' AND result <= 'running' LIMIT 129))",
            (keep,),
        ).fetchone()[0]
        if excess is not None and excess <= keep // 8:
            if excess <= 0:
                return
            window, bound = " ORDER BY started_at, request_id LIMIT ?", excess
    connection.execute(
        "DELETE FROM requests WHERE request_id IN ("
        "SELECT request_id FROM requests WHERE result != 'running'" + window + ")",
        (bound,),
    )


class RequestHistory:
    def __init__(self, path: Path) -> None:
        self.path = path
        self._lock = threading.Lock()
        self._last_cleanup = 0.0
        self._metrics_revision = 0
        self._metrics_cache: OrderedDict[
            tuple[float, float, int], tuple[int, float, dict[str, object]]
        ] = OrderedDict()
        # 进程级一次性 schema 初始化：建表/建索引/PRAGMA/chmod 原先每次
        # 连接都重复执行（每请求 ≥2 次 insert，DDL 即使 IF NOT EXISTS 也
        # 需 schema 解析与锁，串行在 self._lock 内放大排队）。
        self._schema_ready = False
        self._schema_lock = threading.Lock()
        # 写路径长连接复用：所有写方法（insert/clear/recover）都持
        # self._lock 串行执行，同一时刻只有一个线程在用这条连接；WAL
        # 模式下读写分离，长连接与原先的每调用 connect/close 语义一致
        # （每连接 PRAGMA 在获取时已设置）。线程池并发读（query/metrics/
        # options）继续走各自的临时连接，不受写锁串行影响；单条 get 和
        # 写操作共享长连接及写锁，以便读到已提交的起始记录。
        self._write_conn: sqlite3.Connection | None = None
        _ACTIVE_HISTORIES.add(self)

    def close(self) -> None:
        """显式关闭写路径长连接，防止 LRU 驱逐或进程退出时泄漏 sqlite 句柄。"""
        with self._lock:
            conn = self._write_conn
            self._write_conn = None
        if conn is not None:
            with contextlib.suppress(Exception):
                conn.close()

    def __del__(self) -> None:
        conn = getattr(self, "_write_conn", None)
        if conn is not None:
            self._write_conn = None
            with contextlib.suppress(Exception):
                conn.close()

    def _ensure_schema(self, connection: sqlite3.Connection) -> None:
        if self._schema_ready:
            return
        with self._schema_lock:
            if self._schema_ready:
                return
            connection.execute("PRAGMA journal_mode=WAL")
            connection.execute("PRAGMA synchronous=NORMAL")
            connection.execute("PRAGMA secure_delete=ON")
            connection.execute("CREATE TABLE IF NOT EXISTS " + _REQUESTS_TABLE)
            for column in (
                "started_at",
                "model",
                "account_id",
                "key_id",
                "result",
            ):
                connection.execute(
                    f"CREATE INDEX IF NOT EXISTS requests_{column} ON requests({column})"
                )
            connection.execute("CREATE INDEX IF NOT EXISTS " + _FINISHED_ORDER_INDEX)
            self.path.chmod(0o600)
            self._schema_ready = True

    @contextmanager
    def _connect(self) -> Iterator[sqlite3.Connection]:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        self.path.touch(mode=0o600, exist_ok=True)
        connection = sqlite3.connect(self.path, timeout=10)
        try:
            # journal_mode is persistent; these settings are per connection.
            connection.execute("PRAGMA synchronous=NORMAL")
            connection.execute("PRAGMA secure_delete=ON")
            self._ensure_schema(connection)
            with connection:
                yield connection
        finally:
            connection.close()

    @contextmanager
    def _write_connect(self) -> Iterator[sqlite3.Connection]:
        """复用串行访问的长连接（调用方必须已持有 self._lock）。

        每请求 2 次 insert 原先各自 connect+PRAGMA+close（毫秒级系统调用
        开销 × 高并发）；WAL 单写者模型下复用一条连接是等价且标准的做法。
        check_same_thread=False：insert 经 asyncio.to_thread 进入不同工作
        线程，self._lock 已保证同一时刻只有一个线程在用这条连接。
        连接损坏（磁盘错误等）时丢弃重建，不影响正确性。
        """
        conn = self._write_conn
        try:
            if conn is None:
                self.path.parent.mkdir(parents=True, exist_ok=True)
                self.path.touch(mode=0o600, exist_ok=True)
                conn = sqlite3.connect(self.path, timeout=10, check_same_thread=False)
                conn.execute("PRAGMA synchronous=NORMAL")
                conn.execute("PRAGMA secure_delete=ON")
                # 每条写连接单独设置；仅限制 WAL 重用时保留的大小，并非实时上限。
                conn.execute("PRAGMA journal_size_limit=10485760")
                self._ensure_schema(conn)
                self._write_conn = conn
            with conn:
                yield conn
        except Exception:
            # 连接级故障（文件被外部替换/磁盘错误）：丢弃坏连接，下次重建。
            self._write_conn = None
            if conn is not None:
                with contextlib.suppress(Exception):
                    conn.close()
            raise

    def insert(self, record: dict[str, object]) -> None:
        with self._lock, self._write_connect() as connection:
            connection.execute(
                "INSERT OR REPLACE INTO requests VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    record["request_id"],
                    record["started_at"],
                    record["model"],
                    record["account_id"],
                    record["key_id"],
                    record["result"],
                    record["status_code"],
                    json.dumps(record, ensure_ascii=False),
                ),
            )
            now = time.time()
            if now - self._last_cleanup > 60:
                connection.execute(
                    "DELETE FROM requests WHERE result != 'running' AND started_at < ?",
                    (now - settings.history_days * 86400,),
                )
                _trim_finished(connection, settings.history_max_rows)
                self._last_cleanup = now

    def update_delivery(
        self,
        request_id: str,
        result: str,
        status: int,
        first_byte_ms: float | None,
        state: str,
    ) -> None:
        """Update an existing logical run, never resurrect a cleared history row."""
        with self._lock, self._write_connect() as connection:
            changed = connection.execute(
                """
                UPDATE requests SET result = ?, status_code = ?, payload = json_set(
                    payload, '$.result', ?, '$.status_code', ?, '$.first_byte_ms', ?,
                    '$.delivery_state', ?
                ) WHERE request_id = ? AND json_valid(payload)
                  AND json_type(payload, '$.producer_result') = 'text'
                """,
                (result, status, result, status, first_byte_ms, state, request_id),
            ).rowcount
            if changed:
                self._metrics_revision += 1

    def query(
        self,
        *,
        page: int = 1,
        page_size: int = 50,
        model: str = "",
        account_id: str = "",
        key_id: str = "",
        result: str = "",
        search: str = "",
        since: float = 0,
        until: float = 0,
        protocol: str = "",
        retried: bool = False,
        min_elapsed_ms: float = 0,
        summary: bool = False,
    ) -> dict[str, object]:
        clauses, params = RequestHistoryFilters(
            model=model,
            account_id=account_id,
            key_id=key_id,
            result=result,
            search=search,
            since=since,
            until=until,
            protocol=protocol,
            retried=retried,
            min_elapsed_ms=min_elapsed_ms,
        ).conditions()
        where = " WHERE " + " AND ".join(clauses)
        window = f"FROM requests{where}{_ORDERED_WINDOW}"
        projection = _history_projection(summary)
        count_sql = (
            _UNFILTERED_COUNT
            if len(clauses) == 1
            else "SELECT COUNT(*) FROM requests" + where
        )
        positive_page = (
            isinstance(page, int)
            and isinstance(page_size, int)
            and page >= 1
            and page_size > 0
        )
        # The first clause excludes running rows; "failed" is a group, not an equality.
        exact_result_only = len(clauses) == 2 and bool(result) and result != "failed"
        dimension_only_page = (
            len(clauses) == 2 and bool(model or account_id or key_id) and positive_page
        )
        page_first = (
            bool(search or protocol or retried or min_elapsed_ms) and positive_page
        )
        # 只读查询不持进程级写锁（与 metrics 的 WAL 并发读语义一致）：
        # 大范围搜索（COUNT + json_extract LIKE 全表扫描）期间持锁会阻塞
        # 所有请求的 history insert；_ensure_schema 自带 _schema_lock。
        # COUNT 与 SELECT 包进同一显式事务：两条独立 SELECT 各自快照，
        # 并发 insert/清理期间 total 与本页 items 会漂移（分页观感错乱）。
        with self._connect() as connection:
            connection.execute("BEGIN DEFERRED")
            try:
                total = None
                page_query = f"SELECT {projection} {window}"
                if not page_first:
                    total = connection.execute(count_sql, params).fetchone()[0]
                    if (exact_result_only or dimension_only_page) and total > page_size:
                        # A shallow page of a dominant result can scan the
                        # finished-order index instead of sorting every match.
                        # The range probe stops at budget + 1 index entries;
                        # counting running as a nonmatch is conservative.
                        if (
                            exact_result_only
                            and positive_page
                            and (budget := total // 8 - page * page_size) >= 0
                            and connection.execute(
                                "SELECT 1 FROM requests WHERE result < ? "
                                "UNION ALL SELECT 1 FROM requests WHERE result > ? "
                                "LIMIT 1 OFFSET ?",
                                (result, result, budget),
                            ).fetchone()
                            is None
                        ):
                            # Keep equality as a filter, not an index lookup.
                            # Even if every nonmatch is newer, at most one
                            # eighth as many ordered entries need visiting.
                            page_query = (
                                f"SELECT {projection} FROM requests WHERE result != 'running' "
                                "AND (result = ?) IS TRUE" + _ORDERED_WINDOW
                            )
                        else:
                            # Sort keys/rowids; fetch JSON only for the page.
                            page_query = (
                                f"SELECT {_history_projection(summary, 'r.')} FROM ("
                                f"SELECT rowid AS rid, started_at, request_id {window}) AS page "
                                "JOIN requests AS r ON r.rowid = page.rid "
                                "ORDER BY page.started_at DESC, page.request_id DESC"
                            )
                offset = (page - 1) * page_size
                rows = connection.execute(
                    page_query, [*params, page_size, offset]
                ).fetchall()
                if total is None:
                    # A short page proves where matches end, except when a
                    # later offset returned nothing and might be past the end.
                    if len(rows) < page_size and (page == 1 or rows):
                        total = offset + len(rows)
                    else:
                        total = connection.execute(count_sql, params).fetchone()[0]
            except BaseException:
                with contextlib.suppress(sqlite3.Error):
                    connection.rollback()
                raise
            connection.execute("COMMIT")
        # The transaction has finished. Replace each raw SQLite row as we
        # decode it, without holding two complete pages of request history.
        if summary:
            column_count = len(REQUEST_SUMMARY_COLUMNS)
            for index, row in enumerate(rows):
                item: dict[str, object] = dict(
                    zip(REQUEST_SUMMARY_COLUMNS, row[:column_count], strict=True)
                )
                item.update(
                    zip(_SUMMARY_JSON_KEYS, json.loads(row[column_count]), strict=True)
                )
                item["is_stream"] = bool(item["is_stream"])
                item["attempt_count"] = row[column_count + 1]
                rows[index] = item
        else:
            for index, (payload,) in enumerate(rows):
                rows[index] = json.loads(payload)
        return {
            "items": rows,
            "total": total,
            "page": page,
            "page_size": page_size,
        }

    def export(
        self,
        filters: RequestHistoryFilters,
        items_only: bool,
        stop: threading.Event | None = None,
    ) -> RequestHistoryExport:
        """Create a bounded download, closing the SQLite snapshot before sending it."""
        if stop is not None and stop.is_set():
            raise HistoryExportStopped
        clauses, params = filters.conditions()
        where = " WHERE " + " AND ".join(clauses)
        self.path.parent.mkdir(parents=True, exist_ok=True)
        output = tempfile.TemporaryFile(mode="w+b", dir=self.path.parent)  # noqa: SIM115
        interrupted = False
        try:
            output.write(b"[" if items_only else b'{"items":[')
            count = 0
            capped = False
            with self._connect() as connection:
                if stop is not None:
                    # An unproductive SELECT or post-cap COUNT may spend a long
                    # time inside SQLite without returning control to Python.
                    def interrupt_if_stopped() -> bool:
                        nonlocal interrupted
                        interrupted = stop.is_set()
                        return interrupted

                    connection.set_progress_handler(interrupt_if_stopped, 8192)
                connection.execute("BEGIN DEFERRED")
                with contextlib.closing(connection.cursor()) as cursor:
                    rowids = _sparse_export_rowids(cursor, filters, clauses, params)
                    if rowids is None:
                        rows = cursor.execute(
                            "SELECT payload FROM requests INDEXED BY requests_finished_order"
                            + where
                            + _ORDERED_WINDOW,
                            [*params, _EXPORT_PAGE_SIZE, 0],
                        )
                    else:
                        rows = (
                            cursor.execute(
                                "SELECT payload FROM requests WHERE rowid = ?", rid
                            ).fetchone()
                            for rid in rowids
                        )
                    for (raw,) in rows:
                        if stop is not None and stop.is_set():
                            raise HistoryExportStopped
                        encoded = json.dumps(
                            json.loads(raw),
                            ensure_ascii=False,
                            allow_nan=False,
                            separators=(",", ":"),
                        ).encode()
                        # Leave space for punctuation and the total/page fields.
                        if (
                            output.tell() + len(encoded) + 128
                            > settings.history_export_max_bytes
                        ):
                            capped = True
                            break
                        if count:
                            output.write(b",")
                        output.write(encoded)
                        count += 1
                if rowids is not None:
                    total = len(rowids)
                elif capped or count == _EXPORT_PAGE_SIZE:
                    total = connection.execute(
                        "SELECT COUNT(*) FROM requests" + where, params
                    ).fetchone()[0]
                else:
                    total = count
                connection.execute("COMMIT")
            output.write(
                b"]"
                if items_only
                else f'],"total":{total},"page":1,"page_size":{_EXPORT_PAGE_SIZE}}}'.encode()
            )
            size = output.tell()
            output.seek(0)
            return RequestHistoryExport(output, size, count, total)
        except BaseException as exc:
            output.close()
            if (
                interrupted
                and isinstance(exc, sqlite3.OperationalError)
                and getattr(exc, "sqlite_errorcode", None) == sqlite3.SQLITE_INTERRUPT
            ):
                raise HistoryExportStopped from exc
            raise

    def get(self, request_id: str) -> dict[str, object] | None:
        # Serialize with an active insert. A start still queued for the writer
        # has no SQLite row yet, so the live registry covers that interval.
        with self._lock, self._write_connect() as connection:
            row = connection.execute(
                "SELECT payload FROM requests WHERE request_id = ?", (request_id,)
            ).fetchone()
        if row:
            return json.loads(row[0])
        if settings.request_history and self.path == request_history().path:
            return active_request_snapshot(request_id)
        return None

    def clear(self) -> int:
        with self._lock:
            with self._write_connect() as connection:
                count = connection.execute(
                    "DELETE FROM requests WHERE result != 'running'"
                ).rowcount
            self._metrics_revision += 1
            return count

    def recover_interrupted(self) -> int:
        """Called once at server startup, before accepting new requests."""
        with self._lock, self._write_connect() as connection:
            running = connection.execute(
                """
                UPDATE requests SET result = 'interrupted', status_code = 0,
                    payload = json_set(
                        CASE WHEN json_valid(payload) THEN payload ELSE json_object(
                            'request_id', request_id, 'started_at', started_at,
                            'model', model, 'account_id', account_id, 'key_id', key_id
                        ) END,
                        '$.result', 'interrupted', '$.stage', 'finished', '$.error', ?,
                        '$.status_code', 0, '$.elapsed_ms', NULL, '$.first_byte_ms', NULL
                    )
                WHERE result = 'running'
                """,
                ("服务重启前调用未完成",),
            ).rowcount

            awaiting = connection.execute(
                """
                UPDATE requests SET result = 'cancelled', payload = json_set(
                    payload, '$.result', 'cancelled', '$.delivery_state', 'expired'
                ) WHERE result = 'awaiting_delivery' AND json_valid(payload)
                  AND json_extract(payload, '$.delivery_state') = 'awaiting_delivery'
                """
            ).rowcount
            return running + awaiting

    def dashboard_metrics(
        self,
        *,
        since: float,
        until: float,
        lookback_hours: int,
        model: str,
        account_id: str,
    ) -> dict[str, object]:
        """Called by the dashboard's single statistics worker."""
        now = time.time()
        start = max(
            since or now - lookback_hours * 3600, now - settings.history_days * 86400
        )
        end = min(until or now, now)
        if start > end:
            raise ValueError("开始时间不能晚于结束时间")
        # Cache the normal moving dashboard windows. Explicit end times and
        # filtered queries retain their exact read semantics.
        if until or model or account_id:
            return self.metrics(
                since=start, until=end, model=model, account_id=account_id
            )
        key = (since, until, lookback_hours)
        revision = self._metrics_revision
        cached = self._metrics_cache.get(key)
        if cached and cached[0] == revision and cached[1] > time.monotonic():
            self._metrics_cache.move_to_end(key)
            return cached[2]
        result = self.metrics(since=start, until=end)
        self._metrics_cache[key] = (revision, time.monotonic() + 15, result)
        self._metrics_cache.move_to_end(key)
        if len(self._metrics_cache) > 4:
            self._metrics_cache.popitem(last=False)
        return result

    def metrics(
        self, *, since: float, until: float, model: str = "", account_id: str = ""
    ) -> dict[str, object]:
        from aistudio_api.infrastructure.request_metrics import summarize

        fields = {
            "elapsed_ms": "$.elapsed_ms",
            "first_byte_ms": "$.first_byte_ms",
            "account_name": "$.account_name",
            "prompt_tokens": "$.usage.prompt_tokens",
            "completion_tokens": "$.usage.completion_tokens",
            "total_tokens": "$.usage.total_tokens",
            "reasoning_tokens": "$.usage.completion_tokens_details.reasoning_tokens",
            "cached_tokens": "$.usage.cached_tokens",
            "finish_reason": "$.finish_reason",
        }
        columns = ", ".join(
            f"json_extract(payload, '{value}') AS {key}"
            for key, value in fields.items()
        )
        clauses = ["started_at >= ?", "started_at <= ?", "result != 'running'"]
        params: list[object] = [since, until]
        if model:
            clauses.append("(model = ? OR model = ?)")
            clean = model.removeprefix("models/")
            params.extend([clean, "models/" + clean])
        if account_id:
            clauses.append("account_id = ?")
            params.append(account_id)
        # A separate WAL reader can aggregate without blocking request inserts
        # behind the process-wide write lock. Consume rows lazily, preserving
        # exact percentile samples without materializing two full row lists.
        with self._connect() as connection:
            rows = connection.execute(
                "SELECT model, account_id, key_id, result, started_at, "
                + columns
                + ", json_array_length(payload, '$.attempts') AS attempts FROM requests WHERE "
                + " AND ".join(clauses),
                params,
            )
            # Reuse the column names instead of looking each one up in every sqlite3.Row.
            names = tuple(column[0] for column in rows.description)
            return summarize(
                (dict(zip(names, row, strict=True)) for row in rows),
                since=since,
                until=until,
            )

    def options(self) -> dict[str, object]:
        # 只读，不持写锁（同 query）
        with self._connect() as connection:
            return {
                "models": _option_values(connection, "model"),
                "keys": _option_values(connection, "key_id"),
                "history_days": settings.history_days,
                "enabled": settings.request_history,
            }


_ACTIVE_HISTORIES: weakref.WeakSet[RequestHistory] = weakref.WeakSet()


def close_all_histories() -> None:
    """进程退出前关闭所有仍存活的 RequestHistory 长连接。"""
    for history in list(_ACTIVE_HISTORIES):
        with contextlib.suppress(Exception):
            history.close()


atexit.register(close_all_histories)


@lru_cache(maxsize=8)
def _history_at(path: Path) -> RequestHistory:
    return RequestHistory(path)


def request_history() -> RequestHistory:
    return _history_at(resolve_data_dir() / "requests.sqlite3")
