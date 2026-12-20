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
//
// 処理の本体はライブラリ（github.com/kotet/mic-summary-bot）にあり、このコマンドは一定間隔で
// RunCycle を呼ぶサンプルを兼ねています。別の条件で実行したい場合は run を参考に、
// ループの部分を差し替えた独自のコマンドを作ってください。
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

	micsummarybot "github.com/kotet/mic-summary-bot"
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
	cfg, err := micsummarybot.LoadConfig(configPath)
	if err != nil {
		return err
	}
	logger := newLogger(cfg.Log.Level)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bot, err := micsummarybot.New(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer bot.Close()

	if once {
		return bot.RunCycle(ctx)
	}

	// ここから下が定期実行のロジック。独自の条件で実行する場合はこの部分を差し替える。
	logger.Info("起動しました", "interval", cfg.Interval())
	ticker := time.NewTicker(cfg.Interval())
	defer ticker.Stop()
	for {
		// 1サイクルの失敗でプロセスを止めず、次のサイクルで回復を試みる。
		if err := bot.RunCycle(ctx); err != nil && ctx.Err() == nil {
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
	// 不正な値は直後の micsummarybot.New がエラーにするため、ここでの失敗は無視してよい。
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}
