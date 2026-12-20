package micsummarybot_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	micsummarybot "github.com/kotet/mic-summary-bot"
)

type fetcherFunc func(ctx context.Context, url string) ([]micsummarybot.FeedItem, error)

func (f fetcherFunc) Fetch(ctx context.Context, url string) ([]micsummarybot.FeedItem, error) {
	return f(ctx, url)
}

type posterFunc func(ctx context.Context, text string) (string, error)

func (f posterFunc) Post(ctx context.Context, text string) (string, error) { return f(ctx, text) }

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// newConfig はキューブランチの作業ツリーを用意し、それを使う設定を返します。
// Mastodon の認証情報は設定しません。
func newConfig(t *testing.T) *micsummarybot.Config {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git がありません")
	}
	cfg := micsummarybot.DefaultConfig()
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	cfg.Git.Workdir = filepath.Join(root, "queue")
	cfg.Database.Path = filepath.Join(root, "mic.db")
	for _, args := range [][]string{
		{"init", "--quiet", "--bare", bare},
		{"init", "--quiet", cfg.Git.Workdir},
		{"-C", cfg.Git.Workdir, "switch", "--quiet", "--orphan", cfg.Git.Branch},
		{"-C", cfg.Git.Workdir, "-c", "user.name=test", "-c", "user.email=test@example.invalid",
			"commit", "--quiet", "--allow-empty", "-m", "init"},
		{"-C", cfg.Git.Workdir, "remote", "add", "origin", bare},
		{"-C", cfg.Git.Workdir, "push", "--quiet", "-u", "origin", cfg.Git.Branch},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return cfg
}

// 差し替えた取得方法と投稿先だけで、新着の登録から投稿まで進むことを確認する。
func TestCustomFetcherAndPoster(t *testing.T) {
	cfg := newConfig(t)
	ctx := context.Background()
	old := time.Now().Add(-2 * time.Hour)
	items := []micsummarybot.FeedItem{{Link: "https://example.com/old", Title: "既存", PublishedAt: old}}
	var posted []string

	bot, err := micsummarybot.New(ctx, cfg, discard,
		micsummarybot.WithFeedFetcher(fetcherFunc(func(_ context.Context, url string) ([]micsummarybot.FeedItem, error) {
			if url != cfg.Feed.URL {
				t.Errorf("url = %q", url)
			}
			return items, nil
		})),
		micsummarybot.WithPoster(posterFunc(func(_ context.Context, text string) (string, error) {
			posted = append(posted, text)
			return "1", nil
		})))
	if err != nil {
		t.Fatal(err)
	}
	defer bot.Close()
	cycle := func() {
		t.Helper()
		if err := bot.RunCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	cycle() // 初回は既存のアイテムとして登録するだけ

	items = append(items,
		micsummarybot.FeedItem{Link: " https://example.com/new#top ", Title: "新着", PublishedAt: old.Add(time.Hour)},
		micsummarybot.FeedItem{Link: "https://example.com/future", Title: "未来", PublishedAt: time.Now().Add(time.Hour)},
		micsummarybot.FeedItem{Link: "https://example.com/undated", Title: "日時なし"},
		micsummarybot.FeedItem{Title: "リンクなし", PublishedAt: old.Add(time.Hour)})
	cycle()
	files, _ := filepath.Glob(filepath.Join(cfg.Git.Workdir, "queue", "*.json"))
	if len(files) != 1 {
		t.Fatalf("キューファイルが1件ではありません: %v", files)
	}
	var req struct{ ID, Link string }
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	if req.Link != "https://example.com/new" {
		t.Errorf("リンクが正規化されていません: %q", req.Link)
	}

	result, _ := json.Marshal(map[string]any{
		"schema_version": 1, "id": req.ID, "attempt": 1, "decision": "summarize", "summary": "要約本文",
	})
	if err := os.WriteFile(filepath.Join(cfg.Git.Workdir, "results", req.ID+".json"), result, 0o644); err != nil {
		t.Fatal(err)
	}
	cycle()
	cycle()
	if len(posted) != 1 || !strings.Contains(posted[0], "要約本文") {
		t.Errorf("1回だけ投稿されるべきです: %q", posted)
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	ctx := context.Background()
	if _, err := micsummarybot.New(ctx, nil, discard); err == nil {
		t.Error("nil の設定はエラーになるべきです")
	}
	cfg := micsummarybot.DefaultConfig()
	cfg.Queue.MaxAttempts = 0
	_, err := micsummarybot.New(ctx, cfg, discard)
	if err == nil {
		t.Fatal("エラーになるべきです")
	}
	for _, want := range []string{"max_attempts", "instance_url", "access_token"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("エラーに %q が含まれていません: %v", want, err)
		}
	}
}

// 実行中のサイクルと重ならず、待っている間のキャンセルと Close が正しく働くことを確認する。
func TestRunCycleIsSerialized(t *testing.T) {
	cfg := newConfig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	bot, err := micsummarybot.New(context.Background(), cfg, nil,
		micsummarybot.WithPoster(posterFunc(func(context.Context, string) (string, error) { return "", nil })),
		micsummarybot.WithFeedFetcher(fetcherFunc(func(context.Context, string) ([]micsummarybot.FeedItem, error) {
			entered <- struct{}{}
			<-release
			return nil, nil
		})))
	if err != nil {
		t.Fatal(err)
	}
	cycleDone := make(chan error, 1)
	go func() { cycleDone <- bot.RunCycle(context.Background()) }()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := bot.RunCycle(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- bot.Close() }()
	close(release)
	if err := <-cycleDone; err != nil {
		t.Errorf("Close がサイクルの完了を待っていません: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Error(err)
	}
	if err := bot.RunCycle(context.Background()); !errors.Is(err, micsummarybot.ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
	if err := bot.Close(); err != nil {
		t.Errorf("2回目の Close: %v", err)
	}
}
