// Copyright 2026 The Gemini For Kubernetes Development Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package sqlite implements store.Store backed by SQLite in WAL mode.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/store"
	_ "modernc.org/sqlite"
)

var _ store.Store = (*Store)(nil)

// timeLayout is fixed-width RFC3339Nano UTC so lexicographical ordering in SQL
// matches chronological ordering (standard time.RFC3339Nano omits trailing
// fractional zeros, which breaks string comparisons because 'Z' > '.').
const timeLayout = "2006-01-02T15:04:05.000000000Z"

const schemaSQL = `
CREATE TABLE IF NOT EXISTS turns (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	repo_host TEXT NOT NULL,
	repo_owner TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	item_kind TEXT NOT NULL,
	item_id TEXT NOT NULL,
	rule_name TEXT NOT NULL,
	kind TEXT NOT NULL,
	access TEXT NOT NULL,
	bot_login TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	head_sha TEXT NOT NULL DEFAULT '',
	base_branch TEXT NOT NULL DEFAULT '',
	head_branch TEXT NOT NULL DEFAULT '',
	item_updated_at TEXT NOT NULL,
	attempt INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	started_at TEXT,
	finished_at TEXT,
	applied_at TEXT,
	error TEXT NOT NULL DEFAULT '',
	output_json TEXT,
	log_tail TEXT NOT NULL DEFAULT '',
	ack_comment_ids TEXT NOT NULL DEFAULT '[]',
	summary TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_turns_state ON turns(state);
CREATE INDEX IF NOT EXISTS idx_turns_session_created ON turns(session_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_turns_item_state ON turns(repo_host, repo_owner, repo_name, item_kind, item_id, state);

CREATE TABLE IF NOT EXISTS runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	turn_id TEXT NOT NULL,
	repo_host TEXT NOT NULL,
	repo_owner TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	item_kind TEXT NOT NULL,
	item_id TEXT NOT NULL,
	rule_name TEXT NOT NULL,
	state TEXT NOT NULL,
	head_sha TEXT NOT NULL DEFAULT '',
	item_updated_at TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	finished_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_runs_turn_id ON runs(turn_id) WHERE turn_id != '';
CREATE INDEX IF NOT EXISTS idx_runs_item_rule_finished ON runs(repo_host, repo_owner, repo_name, item_kind, item_id, rule_name, finished_at ASC);

CREATE TABLE IF NOT EXISTS acked_comments (
	repo_host TEXT NOT NULL,
	repo_owner TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	comment_id TEXT NOT NULL,
	acked_at TEXT NOT NULL,
	PRIMARY KEY (repo_host, repo_owner, repo_name, comment_id)
);

CREATE TABLE IF NOT EXISTS pause_resets (
	repo_host TEXT NOT NULL,
	repo_owner TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	item_kind TEXT NOT NULL,
	item_id TEXT NOT NULL,
	reset_at TEXT NOT NULL,
	PRIMARY KEY (repo_host, repo_owner, repo_name, item_kind, item_id)
);

CREATE TABLE IF NOT EXISTS stopped_items (
	repo_host TEXT NOT NULL,
	repo_owner TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	item_kind TEXT NOT NULL,
	item_id TEXT NOT NULL,
	PRIMARY KEY (repo_host, repo_owner, repo_name, item_kind, item_id)
);

CREATE TABLE IF NOT EXISTS item_locks (
	repo_host TEXT NOT NULL,
	repo_owner TEXT NOT NULL,
	repo_name TEXT NOT NULL,
	item_kind TEXT NOT NULL,
	item_id TEXT NOT NULL,
	holder TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	PRIMARY KEY (repo_host, repo_owner, repo_name, item_kind, item_id)
);
`

// Store implements store.Store using SQLite.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (or creates) a SQLite database at path, configures WAL mode,
// busy_timeout, and foreign_keys, limits open connections to 1 to avoid
// SQLITE_BUSY races, and creates all required tables and indexes.
func Open(path string) (*Store, error) {
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		dir := filepath.Dir(path)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create sqlite parent dir %s: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %q: %w", p, err)
		}
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}

	return &Store{
		db:  db,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	return s.db.Close()
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(timeLayout), Valid: true}
}

func parseTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q: %w", v, err)
	}
	return t.UTC(), nil
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func marshalAckIDs(ids []domain.CommentID) (string, error) {
	if len(ids) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return "", fmt.Errorf("marshal ack_comment_ids: %w", err)
	}
	return string(b), nil
}

func unmarshalAckIDs(raw string) ([]domain.CommentID, error) {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil, nil
	}
	var ids []domain.CommentID
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("unmarshal ack_comment_ids: %w", err)
	}
	return ids, nil
}

func nullOutputJSON(raw json.RawMessage) sql.NullString {
	if len(raw) == 0 {
		return sql.NullString{}
	}
	return sql.NullString{String: string(raw), Valid: true}
}

const turnColumns = `
	id, session_id, repo_host, repo_owner, repo_name,
	item_kind, item_id, rule_name, kind, access, bot_login,
	external_id, state, head_sha, base_branch, head_branch,
	item_updated_at, attempt, created_at, started_at, finished_at,
	applied_at, error, output_json, log_tail, ack_comment_ids, summary
`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTurn(sc rowScanner) (domain.Turn, error) {
	var (
		t          domain.Turn
		itemUpdStr string
		createdStr string
		startedNS  sql.NullString
		finishedNS sql.NullString
		appliedNS  sql.NullString
		outputNS   sql.NullString
		ackRaw     string
	)
	err := sc.Scan(
		&t.ID, &t.SessionID, &t.Repo.Host, &t.Repo.Owner, &t.Repo.Name,
		&t.ItemKind, &t.ItemID, &t.RuleName, &t.Kind, &t.Access, &t.BotLogin,
		&t.ExternalID, &t.State, &t.HeadSHA, &t.BaseBranch, &t.HeadBranch,
		&itemUpdStr, &t.Attempt, &createdStr, &startedNS, &finishedNS,
		&appliedNS, &t.Error, &outputNS, &t.LogTail, &ackRaw, &t.Summary,
	)
	if err != nil {
		return domain.Turn{}, err
	}
	if t.ItemUpdatedAt, err = parseTime(itemUpdStr); err != nil {
		return domain.Turn{}, err
	}
	if t.CreatedAt, err = parseTime(createdStr); err != nil {
		return domain.Turn{}, err
	}
	if t.StartedAt, err = parseNullTime(startedNS); err != nil {
		return domain.Turn{}, err
	}
	if t.FinishedAt, err = parseNullTime(finishedNS); err != nil {
		return domain.Turn{}, err
	}
	if t.AppliedAt, err = parseNullTime(appliedNS); err != nil {
		return domain.Turn{}, err
	}
	if outputNS.Valid {
		t.OutputJSON = json.RawMessage(outputNS.String)
	}
	if t.AckCommentIDs, err = unmarshalAckIDs(ackRaw); err != nil {
		return domain.Turn{}, err
	}
	return t, nil
}

// CreateTurn inserts a new turn record.
func (s *Store) CreateTurn(ctx context.Context, t domain.Turn) error {
	ackRaw, err := marshalAckIDs(t.AckCommentIDs)
	if err != nil {
		return err
	}
	createdAt := t.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now()
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO turns (`+turnColumns+`) VALUES (
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?
		)`,
		t.ID, t.SessionID, t.Repo.Host, t.Repo.Owner, t.Repo.Name,
		string(t.ItemKind), string(t.ItemID), t.RuleName, string(t.Kind), string(t.Access), t.BotLogin,
		t.ExternalID, string(t.State), t.HeadSHA, t.BaseBranch, t.HeadBranch,
		formatTime(t.ItemUpdatedAt), t.Attempt, formatTime(createdAt),
		formatNullTime(t.StartedAt), formatNullTime(t.FinishedAt),
		formatNullTime(t.AppliedAt), t.Error, nullOutputJSON(t.OutputJSON),
		t.LogTail, ackRaw, t.Summary,
	)
	if err != nil {
		return fmt.Errorf("create turn %s: %w", t.ID, err)
	}
	return nil
}

// GetTurn fetches a turn by ID, returning store.ErrNotFound if it does not exist.
func (s *Store) GetTurn(ctx context.Context, id string) (domain.Turn, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+turnColumns+` FROM turns WHERE id = ?`, id)
	t, err := scanTurn(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Turn{}, store.ErrNotFound
	}
	if err != nil {
		return domain.Turn{}, fmt.Errorf("get turn %s: %w", id, err)
	}
	return t, nil
}

// UpdateTurn updates an existing turn record, returning store.ErrNotFound if it does not exist.
func (s *Store) UpdateTurn(ctx context.Context, t domain.Turn) error {
	ackRaw, err := marshalAckIDs(t.AckCommentIDs)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE turns SET
			session_id = ?, repo_host = ?, repo_owner = ?, repo_name = ?,
			item_kind = ?, item_id = ?, rule_name = ?, kind = ?, access = ?, bot_login = ?,
			external_id = ?, state = ?, head_sha = ?, base_branch = ?, head_branch = ?,
			item_updated_at = ?, attempt = ?, created_at = ?, started_at = ?, finished_at = ?,
			applied_at = ?, error = ?, output_json = ?, log_tail = ?, ack_comment_ids = ?, summary = ?
		WHERE id = ?`,
		t.SessionID, t.Repo.Host, t.Repo.Owner, t.Repo.Name,
		string(t.ItemKind), string(t.ItemID), t.RuleName, string(t.Kind), string(t.Access), t.BotLogin,
		t.ExternalID, string(t.State), t.HeadSHA, t.BaseBranch, t.HeadBranch,
		formatTime(t.ItemUpdatedAt), t.Attempt, formatTime(t.CreatedAt),
		formatNullTime(t.StartedAt), formatNullTime(t.FinishedAt),
		formatNullTime(t.AppliedAt), t.Error, nullOutputJSON(t.OutputJSON),
		t.LogTail, ackRaw, t.Summary, t.ID,
	)
	if err != nil {
		return fmt.Errorf("update turn %s: %w", t.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update turn %s rows affected: %w", t.ID, err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// MarkTurnRunningIfQueued transitions a turn from queued to running with its
// external ID and start time, returning true if the row was updated.
func (s *Store) MarkTurnRunningIfQueued(ctx context.Context, id, externalID string, startedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE turns SET state = ?, external_id = ?, started_at = ?
		WHERE id = ? AND state = ?`,
		string(domain.TurnRunning), externalID, formatTime(startedAt), id, string(domain.TurnQueued),
	)
	if err != nil {
		return false, fmt.Errorf("mark turn %s running: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark turn %s running rows affected: %w", id, err)
	}
	return n > 0, nil
}

// UpdateTurnIfUnapplied updates an existing turn only if applied_at is NULL,
// returning true if the row was updated.
func (s *Store) UpdateTurnIfUnapplied(ctx context.Context, t domain.Turn) (bool, error) {
	ackRaw, err := marshalAckIDs(t.AckCommentIDs)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE turns SET
			session_id = ?, repo_host = ?, repo_owner = ?, repo_name = ?,
			item_kind = ?, item_id = ?, rule_name = ?, kind = ?, access = ?, bot_login = ?,
			external_id = ?, state = ?, head_sha = ?, base_branch = ?, head_branch = ?,
			item_updated_at = ?, attempt = ?, created_at = ?, started_at = ?, finished_at = ?,
			applied_at = ?, error = ?, output_json = ?, log_tail = ?, ack_comment_ids = ?, summary = ?
		WHERE id = ? AND applied_at IS NULL`,
		t.SessionID, t.Repo.Host, t.Repo.Owner, t.Repo.Name,
		string(t.ItemKind), string(t.ItemID), t.RuleName, string(t.Kind), string(t.Access), t.BotLogin,
		t.ExternalID, string(t.State), t.HeadSHA, t.BaseBranch, t.HeadBranch,
		formatTime(t.ItemUpdatedAt), t.Attempt, formatTime(t.CreatedAt),
		formatNullTime(t.StartedAt), formatNullTime(t.FinishedAt),
		formatNullTime(t.AppliedAt), t.Error, nullOutputJSON(t.OutputJSON),
		t.LogTail, ackRaw, t.Summary, t.ID,
	)
	if err != nil {
		return false, fmt.Errorf("update turn %s if unapplied: %w", t.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update turn %s if unapplied rows affected: %w", t.ID, err)
	}
	return n > 0, nil
}

func scanTurns(rows *sql.Rows) ([]domain.Turn, error) {
	defer rows.Close()
	var out []domain.Turn
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListActiveTurns returns all turns in queued or running state, oldest first.
func (s *Store) ListActiveTurns(ctx context.Context) ([]domain.Turn, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+turnColumns+` FROM turns WHERE state IN (?, ?) ORDER BY created_at ASC, rowid ASC`,
		string(domain.TurnQueued), string(domain.TurnRunning),
	)
	if err != nil {
		return nil, fmt.Errorf("list active turns: %w", err)
	}
	return scanTurns(rows)
}

// ListRecentTurns returns up to limit most recent turns for sessionID, newest first.
func (s *Store) ListRecentTurns(ctx context.Context, sessionID string, limit int) ([]domain.Turn, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+turnColumns+` FROM turns WHERE session_id = ? ORDER BY created_at DESC, rowid DESC LIMIT ?`,
		sessionID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list recent turns for %s: %w", sessionID, err)
	}
	return scanTurns(rows)
}

// HasActiveTurnForItem reports whether an item has a queued or running turn.
func (s *Store) HasActiveTurnForItem(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM turns
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ?
		  AND state IN (?, ?)
		LIMIT 1`,
		repo.Host, repo.Owner, repo.Name,
		string(kind), string(id),
		string(domain.TurnQueued), string(domain.TurnRunning),
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check active turn for %s/%s/%s: %w", repo, kind, id, err)
	}
	return true, nil
}

// RecordRun inserts (or updates on matching non-empty turn_id) a run journal entry.
func (s *Store) RecordRun(ctx context.Context, r domain.RunRecord) error {
	finishedAt := r.FinishedAt
	if finishedAt.IsZero() {
		finishedAt = s.now()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (
			turn_id, repo_host, repo_owner, repo_name,
			item_kind, item_id, rule_name, state,
			head_sha, item_updated_at, summary, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(turn_id) WHERE turn_id != '' DO UPDATE SET
			repo_host = excluded.repo_host,
			repo_owner = excluded.repo_owner,
			repo_name = excluded.repo_name,
			item_kind = excluded.item_kind,
			item_id = excluded.item_id,
			rule_name = excluded.rule_name,
			state = excluded.state,
			head_sha = excluded.head_sha,
			item_updated_at = excluded.item_updated_at,
			summary = excluded.summary,
			finished_at = excluded.finished_at`,
		r.TurnID, r.Repo.Host, r.Repo.Owner, r.Repo.Name,
		string(r.ItemKind), string(r.ItemID), r.RuleName, string(r.State),
		r.HeadSHA, formatTime(r.ItemUpdatedAt), r.Summary, formatTime(finishedAt),
	)
	if err != nil {
		return fmt.Errorf("record run %s: %w", r.TurnID, err)
	}
	return nil
}

func scanRun(sc rowScanner) (domain.RunRecord, error) {
	var (
		r          domain.RunRecord
		itemUpdStr string
		finStr     string
	)
	err := sc.Scan(
		&r.TurnID, &r.Repo.Host, &r.Repo.Owner, &r.Repo.Name,
		&r.ItemKind, &r.ItemID, &r.RuleName, &r.State,
		&r.HeadSHA, &itemUpdStr, &r.Summary, &finStr,
	)
	if err != nil {
		return domain.RunRecord{}, err
	}
	if r.ItemUpdatedAt, err = parseTime(itemUpdStr); err != nil {
		return domain.RunRecord{}, err
	}
	if r.FinishedAt, err = parseTime(finStr); err != nil {
		return domain.RunRecord{}, err
	}
	return r, nil
}

const runColumns = `
	turn_id, repo_host, repo_owner, repo_name,
	item_kind, item_id, rule_name, state,
	head_sha, item_updated_at, summary, finished_at
`

// RunsForRule returns all recorded runs for an item and rule, oldest first.
func (s *Store) RunsForRule(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, ruleName string) ([]domain.RunRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+runColumns+` FROM runs
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ? AND rule_name = ?
		ORDER BY finished_at ASC, id ASC`,
		repo.Host, repo.Owner, repo.Name,
		string(kind), string(id), ruleName,
	)
	if err != nil {
		return nil, fmt.Errorf("runs for rule %s: %w", ruleName, err)
	}
	defer rows.Close()
	var out []domain.RunRecord
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LastRunForRule returns the most recent run for an item and rule, or (nil, nil) if none exists.
func (s *Store) LastRunForRule(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, ruleName string) (*domain.RunRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+runColumns+` FROM runs
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ? AND rule_name = ?
		ORDER BY finished_at DESC, id DESC
		LIMIT 1`,
		repo.Host, repo.Owner, repo.Name,
		string(kind), string(id), ruleName,
	)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("last run for rule %s: %w", ruleName, err)
	}
	return &r, nil
}

// MarkCommentsAcked records the given comment IDs as acknowledged (idempotent).
func (s *Store) MarkCommentsAcked(ctx context.Context, repo domain.RepoRef, ids []domain.CommentID) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin mark comments acked: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO acked_comments (repo_host, repo_owner, repo_name, comment_id, acked_at)
		VALUES (?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("prepare mark comments acked: %w", err)
	}
	defer stmt.Close()

	nowStr := formatTime(s.now())
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, repo.Host, repo.Owner, repo.Name, string(id), nowStr); err != nil {
			return fmt.Errorf("mark comment %s acked: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mark comments acked: %w", err)
	}
	return nil
}

// AckedComments returns the subset of ids that have been marked acknowledged.
func (s *Store) AckedComments(ctx context.Context, repo domain.RepoRef, ids []domain.CommentID) (map[domain.CommentID]bool, error) {
	result := make(map[domain.CommentID]bool)
	if len(ids) == 0 {
		return result, nil
	}

	const chunkSize = 500
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, 0, 3+len(chunk))
		args = append(args, repo.Host, repo.Owner, repo.Name)
		for i, id := range chunk {
			placeholders[i] = "?"
			args = append(args, string(id))
		}

		query := `SELECT comment_id FROM acked_comments
			WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
			  AND comment_id IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("query acked comments: %w", err)
		}
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan acked comment: %w", err)
			}
			result[domain.CommentID(cid)] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate acked comments: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close acked comments rows: %w", err)
		}
	}
	return result, nil
}

// GetPauseResetAt returns the pause-reset timestamp for an item, or (nil, nil) if unset.
func (s *Store) GetPauseResetAt(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID) (*time.Time, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `
		SELECT reset_at FROM pause_resets
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ?`,
		repo.Host, repo.Owner, repo.Name, string(kind), string(id),
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get pause reset: %w", err)
	}
	t, err := parseTime(raw)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// SetPauseResetAt upserts the pause-reset timestamp for an item.
func (s *Store) SetPauseResetAt(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO pause_resets (repo_host, repo_owner, repo_name, item_kind, item_id, reset_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_host, repo_owner, repo_name, item_kind, item_id)
		DO UPDATE SET reset_at = excluded.reset_at`,
		repo.Host, repo.Owner, repo.Name, string(kind), string(id), formatTime(at),
	)
	if err != nil {
		return fmt.Errorf("set pause reset: %w", err)
	}
	return nil
}

// GetStoppedSeen reports whether the item was last recorded as carrying the stop label.
func (s *Store) GetStoppedSeen(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM stopped_items
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ?`,
		repo.Host, repo.Owner, repo.Name, string(kind), string(id),
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get stopped seen: %w", err)
	}
	return true, nil
}

// SetStoppedSeen records or clears whether an item is currently seen with the stop label.
func (s *Store) SetStoppedSeen(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, seen bool) error {
	if seen {
		_, err := s.db.ExecContext(ctx, `
			INSERT OR IGNORE INTO stopped_items (repo_host, repo_owner, repo_name, item_kind, item_id)
			VALUES (?, ?, ?, ?, ?)`,
			repo.Host, repo.Owner, repo.Name, string(kind), string(id),
		)
		if err != nil {
			return fmt.Errorf("set stopped seen: %w", err)
		}
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM stopped_items
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ?`,
		repo.Host, repo.Owner, repo.Name, string(kind), string(id),
	)
	if err != nil {
		return fmt.Errorf("clear stopped seen: %w", err)
	}
	return nil
}

// TryAcquireLock atomically acquires a per-item lease if no lock exists,
// the existing lease has expired (expires_at <= now), or the lock is already
// held by holder.
func (s *Store) TryAcquireLock(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, holder string, ttl time.Duration) (bool, error) {
	if holder == "" {
		return false, errors.New("lock holder must not be empty")
	}
	now := s.now()
	nowStr := formatTime(now)
	expStr := formatTime(now.Add(ttl))

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO item_locks (repo_host, repo_owner, repo_name, item_kind, item_id, holder, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_host, repo_owner, repo_name, item_kind, item_id) DO UPDATE SET
			holder = excluded.holder,
			expires_at = excluded.expires_at
		WHERE item_locks.expires_at <= ? OR item_locks.holder = excluded.holder`,
		repo.Host, repo.Owner, repo.Name, string(kind), string(id), holder, expStr, nowStr,
	)
	if err != nil {
		return false, fmt.Errorf("try acquire lock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("try acquire lock rows affected: %w", err)
	}
	return n > 0, nil
}

// RenewLock extends an existing lease if and only if it is currently held by holder.
// Returns store.ErrNotFound if the lock does not exist or is held by another holder.
func (s *Store) RenewLock(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, holder string, ttl time.Duration) error {
	if holder == "" {
		return errors.New("lock holder must not be empty")
	}
	expStr := formatTime(s.now().Add(ttl))
	res, err := s.db.ExecContext(ctx, `
		UPDATE item_locks SET expires_at = ?
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ? AND holder = ?`,
		expStr, repo.Host, repo.Owner, repo.Name, string(kind), string(id), holder,
	)
	if err != nil {
		return fmt.Errorf("renew lock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("renew lock rows affected: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ReleaseLock deletes a lease only if it is currently held by holder.
func (s *Store) ReleaseLock(ctx context.Context, repo domain.RepoRef, kind domain.ItemKind, id domain.ItemID, holder string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM item_locks
		WHERE repo_host = ? AND repo_owner = ? AND repo_name = ?
		  AND item_kind = ? AND item_id = ? AND holder = ?`,
		repo.Host, repo.Owner, repo.Name, string(kind), string(id), holder,
	)
	if err != nil {
		return fmt.Errorf("release lock: %w", err)
	}
	return nil
}
