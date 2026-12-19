package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kotet/mic-summary-bot/internal/feed"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sub", "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func item(link string, published time.Time) feed.Item {
	return feed.Item{ID: feed.ItemID(link), Link: link, Title: "title " + link, PublishedAt: published}
}

var base = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func TestRegisterFeedItems(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)

	// 初回は全件 skipped
	added, err := s.RegisterFeedItems(ctx, []feed.Item{item("a", base), item("b", base.Add(time.Hour))}, base)
	if err != nil || added != 0 {
		t.Fatalf("added = %d, err = %v", added, err)
	}
	got, _ := s.Get(ctx, feed.ItemID("a"))
	if got.Status != StatusSkipped || got.DecisionReason != InitialSkipReason {
		t.Fatalf("初回のアイテムが skipped になっていません: %+v", got)
	}

	// 2回目: 登録済み(b)・最新より古い(old)は登録せず、同時刻(c)と新しいもの(d)を登録
	added, err = s.RegisterFeedItems(ctx, []feed.Item{
		item("b", base.Add(time.Hour)),
		item("old", base.Add(30*time.Minute)),
		item("c", base.Add(time.Hour)),
		item("d", base.Add(2*time.Hour)),
	}, base)
	if err != nil || added != 2 {
		t.Fatalf("added = %d, err = %v", added, err)
	}
	if got, _ := s.Get(ctx, feed.ItemID("old")); got != nil {
		t.Errorf("最新より古いアイテムが登録されています")
	}
	news, _ := s.ListByStatus(ctx, StatusNew)
	if len(news) != 2 || news[0].Link != "c" || news[1].Link != "d" {
		t.Errorf("new のアイテムが公開日時順になっていません: %+v", news)
	}

	// 空のフィードは何もしない
	if added, err := s.RegisterFeedItems(ctx, nil, base); err != nil || added != 0 {
		t.Fatalf("added = %d, err = %v", added, err)
	}
}

func TestEmptyFeedDoesNotInitialize(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if _, err := s.RegisterFeedItems(ctx, nil, base); err != nil {
		t.Fatal(err)
	}
	// 空のフィードの後でも、最初に取得できたアイテムは初回扱い（skipped）
	if _, err := s.RegisterFeedItems(ctx, []feed.Item{item("a", base)}, base); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, feed.ItemID("a")); got.Status != StatusSkipped {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestTransitions(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if _, err := s.RegisterFeedItems(ctx, []feed.Item{item("seed", base)}, base); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterFeedItems(ctx, []feed.Item{item("x", base.Add(time.Hour))}, base); err != nil {
		t.Fatal(err)
	}
	id := feed.ItemID("x")
	now := base.Add(2 * time.Hour)

	if err := s.MarkQueued(ctx, id, 1, now); err != nil {
		t.Fatal(err)
	}
	stale, _ := s.ListStaleQueued(ctx, now.Add(time.Second))
	if len(stale) != 1 {
		t.Errorf("stale = %d", len(stale))
	}

	next := now.Add(3 * time.Hour)
	if err := s.MarkAwaitingRetry(ctx, id, "not_ready", next, now); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.ListDueRetries(ctx, next.Add(-time.Second)); len(due) != 0 {
		t.Errorf("再投入時刻前に返されました")
	}
	due, _ := s.ListDueRetries(ctx, next)
	if len(due) != 1 || due[0].Attempt != 1 || !due[0].NextEnqueueAt.Equal(next) {
		t.Fatalf("due = %+v", due)
	}

	if err := s.MarkQueued(ctx, id, 2, next); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkReadyToPost(ctx, id, "要約", "理由", next); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecordPostFailure(ctx, id, next); err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
	if err := s.MarkPosted(ctx, id, "123", next); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, id)
	if got.Status != StatusPosted || got.MastodonStatusID != "123" || got.Summary != "要約" || got.Attempt != 2 || !got.NextEnqueueAt.IsZero() {
		t.Fatalf("got = %+v", got)
	}

	if err := s.MarkFailed(ctx, "missing", "x", now); err == nil {
		t.Fatal("存在しないアイテムの更新はエラーになるべきです")
	}
}

func TestRecentTitles(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	items := []feed.Item{item("a", base), item("b", base.Add(time.Hour)), item("c", base.Add(2*time.Hour)), item("d", base.Add(3*time.Hour))}
	if _, err := s.RegisterFeedItems(ctx, items, base); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Get(ctx, feed.ItemID("c"))
	titles, err := s.RecentTitles(ctx, c, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(titles) != 2 || titles[0] != "title b" || titles[1] != "title a" {
		t.Errorf("titles = %v", titles)
	}
	if titles, _ := s.RecentTitles(ctx, c, 0); titles == nil || len(titles) != 0 {
		t.Errorf("n=0 では空の（nil でない）スライスを返すべきです: %v", titles)
	}
}
