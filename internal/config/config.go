// Package config は Pi Agent の設定ファイル（config.yaml）を読み込みます。
package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Config は Pi Agent の設定全体です。
type Config struct {
	// IntervalMinutes は処理サイクルの実行間隔（分）です。
	IntervalMinutes int            `yaml:"interval_minutes"`
	Feed            FeedConfig     `yaml:"feed"`
	Database        DatabaseConfig `yaml:"database"`
	Git             GitConfig      `yaml:"git"`
	Queue           QueueConfig    `yaml:"queue"`
	Mastodon        MastodonConfig `yaml:"mastodon"`
	Log             LogConfig      `yaml:"log"`
}

// FeedConfig は監視する RSS フィードの設定です。
type FeedConfig struct {
	URL string `yaml:"url"`
}

// DatabaseConfig は SQLite データベースの設定です。
type DatabaseConfig struct {
	Path string `yaml:"path"`
}

// GitConfig はキューブランチの作業ツリーの設定です。
type GitConfig struct {
	// Workdir はキューブランチを clone したディレクトリです。
	Workdir     string `yaml:"workdir"`
	Remote      string `yaml:"remote"`
	Branch      string `yaml:"branch"`
	AuthorName  string `yaml:"author_name"`
	AuthorEmail string `yaml:"author_email"`
}

// QueueConfig はキュー投入と再試行の設定です。
type QueueConfig struct {
	// RecentTitlesCount はキューファイルに含める直近アイテムのタイトル数です。
	RecentTitlesCount int `yaml:"recent_titles_count"`
	// MaxAttempts は not_ready / error のときにキューへ投入する回数の上限です。
	MaxAttempts int `yaml:"max_attempts"`
	// RetryDelay は再投入までの待ち時間です。
	RetryDelay time.Duration `yaml:"retry_delay"`
	// StaleHours は queued のままこの時間を超えたアイテムを警告する閾値です。
	StaleHours int `yaml:"stale_hours"`
}

// MastodonConfig は投稿先 Mastodon の設定です。
type MastodonConfig struct {
	InstanceURL string `yaml:"instance_url"`
	// AccessToken は ${VAR} 形式で環境変数を参照できます。
	AccessToken     string `yaml:"access_token"`
	Visibility      string `yaml:"visibility"`
	MaxCharacters   int    `yaml:"max_characters"`
	MaxPostAttempts int    `yaml:"max_post_attempts"`
	// Footer は投稿末尾に付ける文言です。空なら付けません。
	Footer string `yaml:"footer"`
}

// LogConfig はログ出力の設定です。
type LogConfig struct {
	// Level は debug / info / warn / error のいずれかです。
	Level string `yaml:"level"`
}

// Default は設定ファイルで省略された項目に使う既定値を返します。
func Default() Config {
	return Config{
		IntervalMinutes: 5,
		Feed:            FeedConfig{URL: "https://www.soumu.go.jp/news.rdf"},
		Database:        DatabaseConfig{Path: "./data/mic.db"},
		Git: GitConfig{
			Workdir:     "./data/queue",
			Remote:      "origin",
			Branch:      "claude/mic-queue",
			AuthorName:  "mic-summary-bot",
			AuthorEmail: "mic-summary-bot@users.noreply.github.com",
		},
		Queue: QueueConfig{
			RecentTitlesCount: 5,
			MaxAttempts:       4,
			RetryDelay:        3 * time.Hour,
			StaleHours:        24,
		},
		Mastodon: MastodonConfig{
			Visibility:      "unlisted",
			MaxCharacters:   500,
			MaxPostAttempts: 3,
		},
		Log: LogConfig{Level: "info"},
	}
}

// Load は path の設定ファイルを読み込み、既定値で補完します。値の検証は Validate で行います。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("設定ファイルを読み込めません: %w", err)
	}
	return Parse(data)
}

// Parse は YAML を解析し、既定値で補完します。値の検証は Validate で行います。
// 設定ファイルに書かれた項目だけが既定値を上書きします。
func Parse(data []byte) (*Config, error) {
	cfg := Default()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("設定ファイルを解析できません: %w", err)
	}
	cfg.Mastodon.AccessToken = os.ExpandEnv(cfg.Mastodon.AccessToken)
	return &cfg, nil
}

// Validate は設定値の妥当性を検査します。問題をすべてまとめて返します。
// Mastodon の接続先と認証情報は、Mastodon に投稿する場合だけ必要なため ValidateCredentials で検査します。
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.IntervalMinutes < 1 {
		add("interval_minutes は1以上にしてください: %d", c.IntervalMinutes)
	}
	if c.Feed.URL == "" {
		add("feed.url が空です")
	}
	if c.Database.Path == "" {
		add("database.path が空です")
	}
	if c.Git.Workdir == "" {
		add("git.workdir が空です")
	}
	if c.Git.Remote == "" {
		add("git.remote が空です")
	}
	if c.Git.Branch == "" {
		add("git.branch が空です")
	}
	if c.Git.AuthorName == "" || c.Git.AuthorEmail == "" {
		add("git.author_name と git.author_email を設定してください")
	}
	if c.Queue.RecentTitlesCount < 0 {
		add("queue.recent_titles_count は0以上にしてください: %d", c.Queue.RecentTitlesCount)
	}
	if c.Queue.MaxAttempts < 1 {
		add("queue.max_attempts は1以上にしてください: %d", c.Queue.MaxAttempts)
	}
	if c.Queue.RetryDelay <= 0 {
		add("queue.retry_delay は正の時間にしてください: %s", c.Queue.RetryDelay)
	}
	if c.Queue.StaleHours < 1 {
		add("queue.stale_hours は1以上にしてください: %d", c.Queue.StaleHours)
	}
	switch c.Mastodon.Visibility {
	case "public", "unlisted", "private", "direct":
	default:
		add("mastodon.visibility は public / unlisted / private / direct のいずれかにしてください: %q", c.Mastodon.Visibility)
	}
	if c.Mastodon.MaxCharacters < 100 {
		add("mastodon.max_characters は100以上にしてください: %d", c.Mastodon.MaxCharacters)
	}
	if c.Mastodon.MaxPostAttempts < 1 {
		add("mastodon.max_post_attempts は1以上にしてください: %d", c.Mastodon.MaxPostAttempts)
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level は debug / info / warn / error のいずれかにしてください: %q", c.Log.Level)
	}
	return errors.Join(errs...)
}

// ValidateCredentials は Mastodon への投稿に必要な接続先と認証情報があるかを検査します。
func (m *MastodonConfig) ValidateCredentials() error {
	var errs []error
	if m.InstanceURL == "" {
		errs = append(errs, errors.New("mastodon.instance_url が空です"))
	}
	if m.AccessToken == "" {
		errs = append(errs, errors.New("mastodon.access_token が空です（環境変数を参照している場合は、その変数が設定されているか確認してください）"))
	}
	return errors.Join(errs...)
}

// Interval は処理サイクルの実行間隔を返します。
func (c *Config) Interval() time.Duration {
	return time.Duration(c.IntervalMinutes) * time.Minute
}
