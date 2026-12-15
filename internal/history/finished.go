package history

import (
	"context"
	"database/sql"
	"strings"

	"aistudioapi/internal/logging"
)

const finishedSource = " FROM finished_requests"
const finishedOrder = " ORDER BY started_at DESC, request_id DESC"
const finishedPage = finishedOrder + " LIMIT ? OFFSET ?"
const hasOrderIndex = `EXISTS (
		SELECT 1 FROM sqlite_schema WHERE type='index' AND tbl_name='finished_requests' AND name='finished_requests_order'
	)`
const noStatistics = `NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name='sqlite_stat1')`
const requestDetails = "(SELECT request_id, payload AS detail FROM requests)"

type pageKind int

const (
	pageDetails pageKind = iota
	pageSummaries
)

// The model and exact-result indexes are not in page order. Leave
// time-ordered account/key lookups and unindexed filters alone.
func (f QueryFilters) hasUnorderedFilter() bool {
	return f.AccountID == "" && f.KeyID == "" &&
		(f.Model != "" || (f.Result != "" && f.Result != "failed"))
}

// With one equality index and a payload filter, counting a common model
// or result can mean a primary-key lookup for almost every row. Only test
// density for that case. Leave competing indexes and ANALYZE plans alone.
func (f QueryFilters) denseCount(ctx context.Context, tx *sql.Tx) (bool, error) {
	needsPayload := f.Protocol != "" || f.Search != "" || f.MinElapsed > 0 || (f.Retried != nil && *f.Retried)
	if !needsPayload || !f.hasUnorderedFilter() || (f.Model != "" && f.Result != "") || f.Since > 0 || f.Until > 0 {
		return false, nil
	}
	index := "finished_requests_model"
	if f.Model == "" {
		index = "finished_requests_result"
	}
	// Count candidates on the covering index, including both model aliases.
	filter, args := (QueryFilters{Model: f.Model, Result: f.Result}).conditions(false)
	query := `SELECT CASE WHEN EXISTS (
		SELECT 1 FROM sqlite_schema WHERE type='index' AND tbl_name='finished_requests' AND name=?
	) AND ` + noStatistics + " THEN (SELECT COUNT(*)" + finishedSource + filter + ") ELSE 0 END"
	var candidates int64
	err := tx.QueryRowContext(ctx, query, append([]any{index}, args...)...).Scan(&candidates)
	if err != nil || candidates <= maxSummaryPageSize {
		return false, err
	}
	// Require a strict majority. Stop at the 2N-th key instead of counting
	// the entire journal for a sparse filter.
	var dense bool
	err = tx.QueryRowContext(ctx, "SELECT NOT EXISTS (SELECT 1"+finishedSource+" LIMIT 1 OFFSET ?)", 2*candidates-1).Scan(&dense)
	return dense, err
}

func (f QueryFilters) countMatches(ctx context.Context, tx *sql.Tx, where string, args []any) (int, error) {
	dense, err := f.denseCount(ctx, tx)
	if err != nil {
		return 0, err
	}
	if dense {
		// Keep the full predicate and bindings, but don't present the
		// equality as an index constraint. NOT INDEXED alone doesn't do
		// that for the WITHOUT ROWID projection.
		where = " WHERE CASE WHEN " + strings.TrimPrefix(where, " WHERE ") + " THEN 1 ELSE 0 END"
	}
	var total int
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*)"+finishedSource+where, args...).Scan(&total)
	return total, err
}

// SQLite can walk the entire model/result index twice even for a tiny
// slice of history. Check just the time range on the same snapshot.
// Only favor that range if it fits in one maximum-size summary page.
// A short duration alone says nothing about the number of rows.
func (f QueryFilters) narrowWindow(ctx context.Context, tx *sql.Tx) (bool, error) {
	if !f.hasUnorderedFilter() || !(f.Since > 0 || f.Until > 0) {
		return false, nil
	}
	where, args := (QueryFilters{Since: f.Since, Until: f.Until}).conditions(false)
	// LIMIT bounds matches, not visits. On an older journal without the
	// order index a small (or empty) window can still cost a full scan.
	// CASE skips that probe without a second round trip or a required index.
	query := "SELECT CASE WHEN " + hasOrderIndex + " THEN NOT EXISTS (SELECT 1" + finishedSource + where + " LIMIT 1 OFFSET ?) ELSE 0 END"
	var narrow bool
	err := tx.QueryRowContext(ctx, query, append(args, maxSummaryPageSize)...).Scan(&narrow)
	return narrow, err
}

// For a popular model or exact result, sorting every match to get the
// first few rows can dominate the read. Try a bounded prefix of the
// existing time index. Cap a miss at 1/16 of the matching count and maxKeys
// keys, and don't try if even an all-matching prefix couldn't fill the page.
func (f QueryFilters) recentPage(projection, where string, args []any, total, offset, size, maxKeys int) (string, []any) {
	limit := min(total/16, maxKeys)
	// The total already counts only rows passing search and JSON filters.
	// A miss can still inspect JSON for nonmatches within this prefix.
	if offset > limit-size || !f.hasUnorderedFilter() {
		return "", nil
	}
	keys := "SELECT request_id, started_at" + finishedSource
	params := make([]any, 0, len(args)+2)
	if f.Until > 0 {
		keys += " WHERE started_at <= ?"
		params = append(params, f.Until)
	}
	keys += finishedOrder + " LIMIT ?"
	params = append(params, limit)
	// Keep the ordered keys on the outside of the lookup. Reapply all
	// filters and the same tie-breaker, LIMIT and OFFSET as the full query.
	return projection + " FROM (" + keys + ") CROSS JOIN finished_requests USING (request_id, started_at)" +
		where + finishedPage, append(params, args...)
}

// Use the same prefix for shallow detail pages, but don't fetch any
// captured bodies until we know the prefix contains the entire page.
func (f QueryFilters) recentDetails(ctx context.Context, tx *sql.Tx, column, where string, args []any, total, offset, size int) (string, []any, error) {
	recent, params := f.recentPage("SELECT request_id, started_at", where, args, total, offset, size, maxSummaryPageSize)
	if recent == "" {
		return "", nil, nil
	}
	// Without the order index finding the prefix may scan the entire
	// table. With ANALYZE SQLite can already favor an ordered lookup.
	var probe bool
	const check = "SELECT " + hasOrderIndex + " AND " + noStatistics
	err := tx.QueryRowContext(ctx, check).Scan(&probe)
	if err != nil || !probe {
		return "", nil, err
	}
	keys := "WITH recent AS MATERIALIZED (" + recent + ") SELECT * FROM recent WHERE (SELECT COUNT(*) FROM recent) = ?"
	return detailsByKey(column, keys), append(params, size), nil
}

// SQLite can seek the summary or detail table before skipping each row.
// Skip on keys alone for deep pages covered by the time, account/time
// or key/time indexes. Reordering the page costs extra, so require at
// least eight skipped pages and two full-size pages of keys. QueryPage
// also has non-HTTP callers; don't introduce an unbounded page sort.
func (f QueryFilters) deepIndexedPage(offset, size int) bool {
	if size > maxSummaryPageSize || offset < max(2*maxSummaryPageSize, 8*size) ||
		f.Model != "" || f.Result != "" || f.Search != "" || f.Protocol != "" ||
		(f.Retried != nil && *f.Retried) || f.MinElapsed > 0 ||
		(f.KeyID != "" && f.AccountID != "") {
		return false
	}
	return true
}

func (f QueryFilters) summaryPage(projection, where string, offset, size int) string {
	if !f.deepIndexedPage(offset, size) {
		return projection + finishedSource + where + finishedPage
	}
	return projection + " FROM (SELECT request_id, started_at" + finishedSource + where + finishedPage +
		") CROSS JOIN finished_requests USING (request_id, started_at)" + finishedOrder
}

// The model and exact-result indexes lack the page ordering. Page on
// keys for these filters at any depth, and for deep indexed scans.
// column is a fixed SQL expression; filter values remain bound parameters.
func (f QueryFilters) detailPage(column, where string, offset, size int) string {
	if f.Model == "" && (f.Result == "" || f.Result == "failed") && !f.deepIndexedPage(offset, size) {
		return "SELECT " + column + finishedSource + " LEFT JOIN " + requestDetails + " USING (request_id)" + where + finishedPage
	}
	return detailsByKey(column, "SELECT request_id, started_at"+finishedSource+where+finishedPage)
}

func detailsByKey(column, keys string) string {
	// Sort and page keys, not captured documents. The outer ORDER BY is
	// still required. GROUP BY on the same unique keys lets SQLite finish
	// that sort before the scalar lookup (NULL for a missing document).
	return "SELECT (SELECT " + column + " FROM " + requestDetails + " AS d WHERE page.request_id = d.request_id)" +
		" FROM (" + keys + ") AS page GROUP BY started_at, request_id" + finishedOrder
}

// initFinishedIndex keeps frequently queried fields on small SQLite pages.
// The original table remains the source of truth for full records. Triggers
// maintain the index in the same transaction as the underlying writes.
func initFinishedIndex(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Acquire the write lock before inspecting the schema so two processes
	// opening the same database cannot race to migrate it.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	var exists bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'finished_requests')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if err := createFinishedProjection(ctx, conn); err != nil {
			return err
		}
	}
	// Keep the number of indexes per write unchanged. Key and account
	// filters count a time range in the index and scan it backwards for
	// the newest page, including the request ID tie-breaker.
	// Leave model alone: it also matches the models/ alias and changing its
	// scan order would reorder the dashboard's per-model account lists.
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS finished_requests_account`,
		`DROP INDEX IF EXISTS finished_requests_key`,
		`CREATE INDEX IF NOT EXISTS finished_requests_account_time ON finished_requests(account_id, started_at, request_id)`,
		`CREATE INDEX IF NOT EXISTS finished_requests_key_time ON finished_requests(key_id, started_at, request_id)`,
	} {
		if _, err = conn.ExecContext(ctx, stmt); err != nil {
			break
		}
	}
	if err == nil {
		_, err = conn.ExecContext(ctx, "COMMIT")
	}
	if err != nil && exists {
		// Roll back the entire optimization. An existing journal works with
		// its original indexes and can retry the migration on the next open.
		logging.Warning("history", "升级历史筛选索引失败，保留原索引: %v", err)
		return nil
	}
	return err
}

func createFinishedProjection(ctx context.Context, conn *sql.Conn) error {
	for _, stmt := range []string{
		`CREATE TABLE finished_requests (
			request_id TEXT PRIMARY KEY NOT NULL, started_at REAL NOT NULL, model TEXT NOT NULL,
			account_id TEXT NOT NULL, key_id TEXT NOT NULL, result TEXT NOT NULL,
			status_code INTEGER NOT NULL, payload TEXT NOT NULL
		) WITHOUT ROWID`,
		`CREATE VIEW finished_request_projection AS
			SELECT request_id, started_at, model, account_id, key_id, result, status_code,
			CASE WHEN json_valid(payload) THEN json_object(
				'requested_model', json_extract(payload, '$.requested_model'),
				'protocol', json_extract(payload, '$.protocol'),
				'account_name', json_extract(payload, '$.account_name'),
				'stage', json_extract(payload, '$.stage'),
				'is_stream', json_extract(payload, '$.is_stream'),
				'elapsed_ms', json_extract(payload, '$.elapsed_ms'),
				'first_byte_ms', json_extract(payload, '$.first_byte_ms'),
				'attempt_count', json_array_length(payload, '$.attempts'),
				'finish_reason', json_extract(payload, '$.finish_reason'),
				'delivery_state', json_extract(payload, '$.delivery_state'),
				'prompt_tokens', json_extract(payload, '$.usage.prompt_tokens'),
				'completion_tokens', json_extract(payload, '$.usage.completion_tokens'),
				'total_tokens', json_extract(payload, '$.usage.total_tokens'),
				'reasoning_tokens', COALESCE(json_extract(payload, '$.usage.completion_tokens_details.reasoning_tokens'),
					json_extract(payload, '$.usage.reasoning_tokens')),
				'cached_tokens', json_extract(payload, '$.usage.cached_tokens')
			) ELSE '{}' END AS payload
			FROM requests WHERE result != 'running'`,
		`INSERT INTO finished_requests SELECT * FROM finished_request_projection`,
		`CREATE INDEX finished_requests_order ON finished_requests(started_at DESC, request_id DESC)`,
		`CREATE INDEX finished_requests_model ON finished_requests(model)`,
		`CREATE INDEX finished_requests_result ON finished_requests(result)`,
		`CREATE TRIGGER finished_request_insert AFTER INSERT ON requests BEGIN
			DELETE FROM finished_requests WHERE request_id = NEW.request_id AND NEW.result = 'running';
			INSERT OR REPLACE INTO finished_requests SELECT * FROM finished_request_projection WHERE request_id = NEW.request_id;
		END`,
		`CREATE TRIGGER finished_request_update AFTER UPDATE ON requests BEGIN
			DELETE FROM finished_requests WHERE request_id = OLD.request_id;
			INSERT INTO finished_requests SELECT * FROM finished_request_projection WHERE request_id = NEW.request_id;
		END`,
		`CREATE TRIGGER finished_request_delete AFTER DELETE ON requests BEGIN
			DELETE FROM finished_requests WHERE request_id = OLD.request_id;
		END`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
