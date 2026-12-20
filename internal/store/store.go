// Package store は Pi Agent のアイテムの状態を SQLite に保存します。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "github.com/glebarez/go-sqlite" // SQLite ドライバ（CGO 不要）

	"github.com/kotet/mic-summary-bot/internal/feed"
)

// Status はアイテムの処理状態です。
type Status string

const (
	// StatusNew は登録済みでキューに未投入の状態です。
	StatusNew Status = "new"
	// StatusQueued はキューに投入し、結果を待っている状態です。
	StatusQueued Status = "queued"
	// StatusAwaitingRetry は not_ready / error の結果を受けて、再投入を待っている状態です。
	StatusAwaitingRetry Status = "awaiting_retry"
	// StatusReadyToPost は要約を受け取り、投稿を待っている状態です。
	StatusReadyToPost Status = "ready_to_post"
	// StatusPosted は投稿済みの状態です。
	StatusPosted Status = "posted"
	// StatusSkipped は投稿しないと決まった状態です。
	StatusSkipped Status = "skipped"
	// StatusFailed は再試行の上限に達して投稿されないことが確定した状態です。
	StatusFailed Status = "failed"
)

// InitialSkipReason は初回起動時に既存アイテムを skipped にするときの理由です。
const InitialSkipReason = "初回起動時の既存アイテム"

// timeLayout は日時を保存する形式です。固定長にして文字列比較で大小を判定できるようにします。
const timeLayout = "2006-01-02T15:04:05.000000000Z"

const lastPublishedAtKey = "last_published_at"

// Item は items テーブルの1行です。
type Item struct {
	ID               string
	Link             string
	Title            string
	PublishedAt      time.Time
	Status           Status
	Attempt          int
	NextEnqueueAt    time.Time // ゼロ値は未設定
	EnqueuedAt       time.Time // ゼロ値は未設定
	DecisionReason   string
	Summary          string
	PostAttempts     int
	MastodonStatusID string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Store は SQLite データベースです。
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS items (
	id                 TEXT PRIMARY KEY,
	link               TEXT NOT NULL UNIQUE,
	title              TEXT NOT NULL,
	published_at       TEXT NOT NULL,
	status             TEXT NOT NULL,
	attempt            INTEGER NOT NULL DEFAULT 0,
	next_enqueue_at    TEXT,
	enqueued_at        TEXT,
	decision_reason    TEXT NOT NULL DEFAULT '',
	summary            TEXT NOT NULL DEFAULT '',
	post_attempts      INTEGER NOT NULL DEFAULT 0,
	mastodon_status_id TEXT NOT NULL DEFAULT '',
	created_at         TEXT NOT NULL,
	updated_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS items_status ON items (status);
CREATE INDEX IF NOT EXISTS items_published_at ON items (published_at);
CREATE TABLE IF NOT EXISTS feed_state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// Open はデータベースを開き、テーブルが無ければ作成します。親ディレクトリが無ければ作成します。
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("データベースのディレクトリを作成できません: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("データベースを開けません: %w", err)
	}
	// 書き込みの競合を避けるため接続を1本に限定する。
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("テーブルを作成できません: %w", err)
	}
	return &Store{db: db}, nil
}

// Close はデータベースを閉じます。
func (s *Store) Close() error { return s.db.Close() }

// RegisterFeedItems はフィードから取得したアイテムを登録し、新規に new で登録した件数を返します。
//
//   - 初回（last_published_at が未設定）は、全アイテムを skipped で登録する。起動直後に過去分を投稿しないため。
//   - 2回目以降は、既に登録済みのものと、公開日時が last_published_at より古いものを登録しない。
//   - 最後に last_published_at を、これまでの値と今回のアイテムの公開日時の最大値に更新する。
func (s *Store) RegisterFeedItems(ctx context.Context, items []feed.Item, now time.Time) (added int, err error) {
	if len(items) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			tx.Rollback()
		}
	}()

	last, initialized, err := lastPublishedAt(ctx, tx)
	if err != nil {
		return 0, err
	}
	latest := last
	for _, it := range items {
		if it.PublishedAt.After(latest) {
			latest = it.PublishedAt
		}
		status, reason := StatusNew, ""
		if !initialized {
			status, reason = StatusSkipped, InitialSkipReason
		} else if it.PublishedAt.Before(last) {
			continue
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO items (id, link, title, published_at, status, decision_reason, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING`,
			it.ID, it.Link, it.Title, formatTime(it.PublishedAt), status, reason, formatTime(now), formatTime(now))
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 && status == StatusNew {
			added++
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO feed_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		lastPublishedAtKey, formatTime(latest)); err != nil {
		return 0, err
	}
	return added, tx.Commit()
}

func lastPublishedAt(ctx context.Context, tx *sql.Tx) (time.Time, bool, error) {
	var v string
	err := tx.QueryRowContext(ctx, `SELECT value FROM feed_state WHERE key = ?`, lastPublishedAtKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	t, err := parseTime(v)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("feed_state.%s が不正です: %w", lastPublishedAtKey, err)
	}
	return t, true, nil
}

const itemColumns = `id, link, title, published_at, status, attempt, next_enqueue_at, enqueued_at,
	decision_reason, summary, post_attempts, mastodon_status_id, created_at, updated_at`

// Get はアイテムを返します。存在しなければ nil を返します。
func (s *Store) Get(ctx context.Context, id string) (*Item, error) {
	items, err := s.query(ctx, `SELECT `+itemColumns+` FROM items WHERE id = ?`, id)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return &items[0], nil
}

// ListByStatus は status のアイテムを公開日時の古い順に返します。
func (s *Store) ListByStatus(ctx context.Context, status Status) ([]Item, error) {
	return s.query(ctx, `SELECT `+itemColumns+` FROM items WHERE status = ? ORDER BY published_at, id`, status)
}

// ListDueRetries は再投入時刻が now 以前の awaiting_retry のアイテムを返します。
func (s *Store) ListDueRetries(ctx context.Context, now time.Time) ([]Item, error) {
	return s.query(ctx, `SELECT `+itemColumns+` FROM items
		WHERE status = ? AND next_enqueue_at <= ? ORDER BY published_at, id`,
		StatusAwaitingRetry, formatTime(now))
}

// ListStaleQueued はキュー投入日時が before より前の queued のアイテムを返します。
func (s *Store) ListStaleQueued(ctx context.Context, before time.Time) ([]Item, error) {
	return s.query(ctx, `SELECT `+itemColumns+` FROM items
		WHERE status = ? AND enqueued_at < ? ORDER BY enqueued_at, id`,
		StatusQueued, formatTime(before))
}

// RecentTitles は item より前（同時刻を含む）に公開された他のアイテムのタイトルを、新しい順に最大 n 件返します。
func (s *Store) RecentTitles(ctx context.Context, item *Item, n int) ([]string, error) {
	titles := []string{}
	if n <= 0 {
		return titles, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT title FROM items
		WHERE id <> ? AND published_at <= ? ORDER BY published_at DESC, id LIMIT ?`,
		item.ID, formatTime(item.PublishedAt), n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		titles = append(titles, t)
	}
	return titles, rows.Err()
}

// MarkQueued はアイテムを試行番号 attempt でキューに投入した状態にします。
func (s *Store) MarkQueued(ctx context.Context, id string, attempt int, now time.Time) error {
	return s.update(ctx, id, now, `status = ?, attempt = ?, enqueued_at = ?, next_enqueue_at = NULL`,
		StatusQueued, attempt, formatTime(now))
}

// MarkReadyToPost は要約を保存し、投稿待ちにします。
func (s *Store) MarkReadyToPost(ctx context.Context, id, summary, reason string, now time.Time) error {
	return s.update(ctx, id, now, `status = ?, summary = ?, decision_reason = ?, post_attempts = 0`,
		StatusReadyToPost, summary, reason)
}

// MarkSkipped は投稿しない状態にします。
func (s *Store) MarkSkipped(ctx context.Context, id, reason string, now time.Time) error {
	return s.update(ctx, id, now, `status = ?, decision_reason = ?`, StatusSkipped, reason)
}

// MarkAwaitingRetry は nextAt 以降に再投入する状態にします。
func (s *Store) MarkAwaitingRetry(ctx context.Context, id, reason string, nextAt, now time.Time) error {
	return s.update(ctx, id, now, `status = ?, decision_reason = ?, next_enqueue_at = ?`,
		StatusAwaitingRetry, reason, formatTime(nextAt))
}

// MarkFailed は投稿されないことが確定した状態にします。
func (s *Store) MarkFailed(ctx context.Context, id, reason string, now time.Time) error {
	return s.update(ctx, id, now, `status = ?, decision_reason = ?, next_enqueue_at = NULL`, StatusFailed, reason)
}

// MarkPosted は投稿済みにし、投稿IDを保存します。
func (s *Store) MarkPosted(ctx context.Context, id, statusID string, now time.Time) error {
	return s.update(ctx, id, now, `status = ?, mastodon_status_id = ?, post_attempts = post_attempts + 1`,
		StatusPosted, statusID)
}

// RecordPostFailure は投稿の失敗回数を1増やし、増やした後の回数を返します。
func (s *Store) RecordPostFailure(ctx context.Context, id string, now time.Time) (int, error) {
	if err := s.update(ctx, id, now, `post_attempts = post_attempts + 1`); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT post_attempts FROM items WHERE id = ?`, id).Scan(&n)
	return n, err
}

// update は id のアイテムの set 句を更新し、updated_at を now にします。
// args は set 句のプレースホルダに対応させます。
func (s *Store) update(ctx context.Context, id string, now time.Time, set string, args ...any) error {
	args = append(args, formatTime(now), id)
	res, err := s.db.ExecContext(ctx, `UPDATE items SET `+set+`, updated_at = ? WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("アイテムが見つかりません: %s", id)
	}
	return nil
}

func (s *Store) query(ctx context.Context, q string, args ...any) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Item
	for rows.Next() {
		var (
			it                                       Item
			published, created, updated              string
			nextEnqueue, enqueued                    sql.NullString
		)
		if err := rows.Scan(&it.ID, &it.Link, &it.Title, &published, &it.Status, &it.Attempt,
			&nextEnqueue, &enqueued, &it.DecisionReason, &it.Summary, &it.PostAttempts,
			&it.MastodonStatusID, &created, &updated); err != nil {
			return nil, err
		}
		for _, f := range []struct {
			dst *time.Time
			src sql.NullString
		}{
			{&it.PublishedAt, sql.NullString{String: published, Valid: true}},
			{&it.NextEnqueueAt, nextEnqueue},
			{&it.EnqueuedAt, enqueued},
			{&it.CreatedAt, sql.NullString{String: created, Valid: true}},
			{&it.UpdatedAt, sql.NullString{String: updated, Valid: true}},
		} {
			if !f.src.Valid {
				continue
			}
			t, err := parseTime(f.src.String)
			if err != nil {
				return nil, fmt.Errorf("アイテム %s の日時が不正です: %w", it.ID, err)
			}
			*f.dst = t
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) (time.Time, error) { return time.Parse(timeLayout, s) }
