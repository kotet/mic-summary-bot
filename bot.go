// Package micsummarybot は、総務省の新着情報 RSS を監視し、Claude Code の定期タスクが作成した
// 要約を投稿する Pi Agent をライブラリとして提供します。
//
// このパッケージが行うのは処理サイクル1回分の実行（[Bot.RunCycle]）だけで、いつ実行するかは
// 呼び出し側が決めます。一定間隔で繰り返す例は cmd/mic-summary-bot にあります。
//
//	cfg, err := micsummarybot.LoadConfig("config.yaml")
//	if err != nil {
//		return err
//	}
//	bot, err := micsummarybot.New(ctx, cfg, logger)
//	if err != nil {
//		return err
//	}
//	defer bot.Close()
//	return bot.RunCycle(ctx) // 好きなタイミングで繰り返し呼ぶ
//
// 投稿先と RSS の取得方法は [WithPoster] と [WithFeedFetcher] で差し替えられます。
package micsummarybot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kotet/mic-summary-bot/internal/agent"
	"github.com/kotet/mic-summary-bot/internal/config"
	"github.com/kotet/mic-summary-bot/internal/feed"
	"github.com/kotet/mic-summary-bot/internal/gitq"
	"github.com/kotet/mic-summary-bot/internal/post"
	"github.com/kotet/mic-summary-bot/internal/queue"
	"github.com/kotet/mic-summary-bot/internal/store"
)

// ErrClosed は、Close した Bot の RunCycle を呼んだことを表します。
var ErrClosed = errors.New("Bot は既に Close されています")

// Config は Bot の設定です。各項目は config.example.yaml を参照してください。
// コードで組み立てる場合は、ゼロ値ではなく [DefaultConfig] の値を変更して使ってください。
//
// IntervalMinutes と Log は実行する側のための設定で、Bot 自身は値の検証以外に使いません。
type Config = config.Config

// DefaultConfig は既定値の入った設定を返します。
// Mastodon に投稿する場合は Mastodon.InstanceURL と Mastodon.AccessToken の設定が必要です。
func DefaultConfig() *Config {
	cfg := config.Default()
	return &cfg
}

// LoadConfig は YAML の設定ファイルを読み込み、省略された項目を既定値で補います。
// 値の妥当性は [New] が検証します。
func LoadConfig(path string) (*Config, error) { return config.Load(path) }

// Poster は組み立て済みの投稿本文を投稿し、投稿先での ID を返します。
// エラーを返すと、mastodon.max_post_attempts に達するまで次のサイクル以降で再試行します。
// 応答が無いときに処理サイクル全体が止まらないよう、実装側で時間制限を設けてください。
type Poster interface {
	Post(ctx context.Context, text string) (statusID string, err error)
}

// FeedItem はフィードの1件のアイテムです。
type FeedItem struct {
	// Link はアイテムを一意に識別する URL です。フラグメント（#以降）は無視します。
	Link        string
	Title       string
	PublishedAt time.Time
}

// FeedFetcher はフィードのアイテムを取得します。url は設定の feed.url です。
//
// 登録済みのアイテムを含めて返してかまいません。リンクか公開日時が空のもの、
// 公開日時が未来のものは Bot が除外します。
// エラーを返すと、Bot は警告をログに出し、新着の登録を飛ばしてサイクルを続けます。
// 応答が無いときに処理サイクル全体が止まらないよう、実装側で時間制限を設けてください。
type FeedFetcher interface {
	Fetch(ctx context.Context, url string) ([]FeedItem, error)
}

// Option は [New] の動作を変更します。
type Option func(*options)

type options struct {
	poster  Poster
	fetcher FeedFetcher
}

// WithPoster は投稿先を p に差し替えます。nil なら Mastodon に投稿します。
// 差し替えた場合、mastodon.instance_url と mastodon.access_token は不要です。
// 本文の組み立てには引き続き mastodon.max_characters と mastodon.footer を使います。
func WithPoster(p Poster) Option { return func(o *options) { o.poster = p } }

// WithFeedFetcher はフィードの取得方法を f に差し替えます。nil なら feed.url の RSS を取得します。
func WithFeedFetcher(f FeedFetcher) Option { return func(o *options) { o.fetcher = f } }

// Bot は処理サイクルを実行します。[New] で作成し、使い終わったら [Bot.Close] を呼んでください。
// メソッドは複数の goroutine から同時に呼べます。
//
// 同じデータベースと作業ツリーを、複数の Bot やプロセスで同時に使わないでください。
type Bot struct {
	agent *agent.Agent
	store *store.Store
	// sem は処理サイクルと Close を1つずつ実行するためのセマフォです。closed も保護します。
	sem    chan struct{}
	closed bool
}

// New は設定を検証し、キューブランチの作業ツリーとデータベースを開いて Bot を作成します。
// 設定値に問題があれば、すべてまとめて返します。cfg は複製するため、後から変更しても影響しません。
// logger が nil なら slog.Default() を使います。ctx は New の中の処理だけに使います。
func New(ctx context.Context, cfg *Config, logger *slog.Logger, opts ...Option) (*Bot, error) {
	if cfg == nil {
		return nil, errors.New("設定が nil です")
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	c := *cfg
	err := c.Validate()
	if o.poster == nil {
		err = errors.Join(err, c.Mastodon.ValidateCredentials())
	}
	if err != nil {
		return nil, fmt.Errorf("設定が不正です:\n%w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}

	repo := &gitq.Repo{
		Dir:         c.Git.Workdir,
		Remote:      c.Git.Remote,
		Branch:      c.Git.Branch,
		AuthorName:  c.Git.AuthorName,
		AuthorEmail: c.Git.AuthorEmail,
	}
	if err := repo.Check(ctx); err != nil {
		return nil, err
	}
	st, err := store.Open(c.Database.Path)
	if err != nil {
		return nil, err
	}

	a := &agent.Agent{
		Config: &c,
		Store:  st,
		Dir:    queue.NewDir(c.Git.Workdir),
		Git:    repo,
		Logger: logger,
	}
	if o.poster != nil {
		a.Poster = o.poster
	} else {
		a.Poster = post.NewMastodonPoster(c.Mastodon.InstanceURL, c.Mastodon.AccessToken, c.Mastodon.Visibility)
	}
	if o.fetcher != nil {
		a.Feed = &fetcherAdapter{fetcher: o.fetcher, logger: logger}
	} else {
		a.Feed = feed.NewFetcher(logger)
	}
	return &Bot{agent: a, store: st, sem: make(chan struct{}, 1)}, nil
}

// RunCycle は処理サイクル（結果の取り込み、投稿、RSS の取得、キューへの投入）を1回実行します。
//
// 通信の失敗など次のサイクルで回復しうる問題はログに出して続行し、データベースやファイルの
// 操作に失敗した場合などにエラーを返します。エラーの後も、再び呼べば続きから回復を試みます。
// 別のサイクルが実行中なら、終わるか ctx がキャンセルされるまで待ちます。
// Close の後に呼ぶと [ErrClosed] を返します。
func (b *Bot) RunCycle(ctx context.Context) error {
	select {
	case b.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-b.sem }()
	if b.closed {
		return ErrClosed
	}
	return b.agent.RunCycle(ctx)
}

// Close は実行中の処理サイクルが終わるのを待ってからデータベースを閉じます。
// すぐに終えたい場合は、先に RunCycle の ctx をキャンセルしてください。2回目以降は何もしません。
func (b *Bot) Close() error {
	b.sem <- struct{}{}
	defer func() { <-b.sem }()
	if b.closed {
		return nil
	}
	b.closed = true
	return b.store.Close()
}

// fetcherAdapter は利用者の FeedFetcher を、標準の取得処理と同じ規則で正規化して agent に渡します。
type fetcherAdapter struct {
	fetcher FeedFetcher
	logger  *slog.Logger
}

func (f *fetcherAdapter) Fetch(ctx context.Context, url string, now time.Time) ([]feed.Item, error) {
	src, err := f.fetcher.Fetch(ctx, url)
	if err != nil {
		return nil, err
	}
	items := make([]feed.Item, 0, len(src))
	for _, it := range src {
		items = append(items, feed.Item{Link: it.Link, Title: it.Title, PublishedAt: it.PublishedAt})
	}
	return feed.Normalize(items, now, f.logger), nil
}
