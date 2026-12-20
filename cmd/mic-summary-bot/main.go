// Command mic-summary-bot は Raspberry Pi で常駐する Pi Agent です。
//
// 総務省の新着情報 RSS を監視して新着を Git のキューブランチに書き出し、
// Claude Code の定期タスクが書き込んだ要約を Mastodon に投稿します。
//
// 使い方:
//
//	mic-summary-bot [-config config.yaml] [-once]
//
// -once を付けると処理サイクルを1回だけ実行して終了します（cron や systemd timer から起動する場合）。
// 付けない場合は interval_minutes ごとに処理サイクルを繰り返し、SIGINT / SIGTERM で終了します。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kotet/mic-summary-bot/internal/agent"
	"github.com/kotet/mic-summary-bot/internal/config"
	"github.com/kotet/mic-summary-bot/internal/feed"
	"github.com/kotet/mic-summary-bot/internal/gitq"
	"github.com/kotet/mic-summary-bot/internal/post"
	"github.com/kotet/mic-summary-bot/internal/queue"
	"github.com/kotet/mic-summary-bot/internal/store"
)

func main() {
	configPath := flag.String("config", "config.yaml", "設定ファイルのパス")
	once := flag.Bool("once", false, "処理サイクルを1回だけ実行して終了する")
	flag.Parse()

	if err := run(*configPath, *once); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(configPath string, once bool) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	logger := newLogger(cfg.Log.Level)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	repo := &gitq.Repo{
		Dir:         cfg.Git.Workdir,
		Remote:      cfg.Git.Remote,
		Branch:      cfg.Git.Branch,
		AuthorName:  cfg.Git.AuthorName,
		AuthorEmail: cfg.Git.AuthorEmail,
	}
	if err := repo.Check(ctx); err != nil {
		return err
	}

	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer st.Close()

	a := &agent.Agent{
		Config: cfg,
		Store:  st,
		Dir:    queue.NewDir(cfg.Git.Workdir),
		Git:    repo,
		Feed:   feed.NewFetcher(logger),
		Poster: post.NewMastodonPoster(cfg.Mastodon.InstanceURL, cfg.Mastodon.AccessToken, cfg.Mastodon.Visibility),
		Logger: logger,
	}

	if once {
		return a.RunCycle(ctx)
	}

	logger.Info("起動しました", "interval", cfg.Interval())
	ticker := time.NewTicker(cfg.Interval())
	defer ticker.Stop()
	for {
		// 1サイクルの失敗でプロセスを止めず、次のサイクルで回復を試みる。
		if err := a.RunCycle(ctx); err != nil && ctx.Err() == nil {
			logger.Error("処理サイクルが失敗しました", "error", err)
		}
		select {
		case <-ctx.Done():
			logger.Info("終了します")
			return nil
		case <-ticker.C:
		}
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	// config.Validate で検証済みのため、ここでの失敗は無視してよい。
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}
