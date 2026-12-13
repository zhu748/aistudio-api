package history

import (
	"context"
	"database/sql"

	"aistudioapi/internal/logging"
)

const finishedSource = " FROM finished_requests"
const finishedWithDetail = ` FROM finished_requests LEFT JOIN
	(SELECT request_id, payload AS detail FROM requests) USING (request_id)`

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
