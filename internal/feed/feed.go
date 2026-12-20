// Package feed は RSS フィードを取得し、登録対象のアイテムに変換します。
package feed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
)

// Item はフィードから取り出した1件のアイテムです。
type Item struct {
	// ID は正規化後のリンクの SHA-256（16進64文字）です。
	ID          string
	Link        string
	Title       string
	PublishedAt time.Time
}

// Fetcher は RSS フィードを取得します。
type Fetcher struct {
	parser *gofeed.Parser
	logger *slog.Logger
}

// NewFetcher は Fetcher を作成します。
func NewFetcher(logger *slog.Logger) *Fetcher {
	p := gofeed.NewParser()
	p.Client = &http.Client{Timeout: 60 * time.Second}
	p.UserAgent = "mic-summary-bot"
	return &Fetcher{parser: p, logger: logger}
}

// Fetch は url のフィードを取得し、now 時点で登録してよいアイテムを返します。
// 公開日時が無いもの、公開日時が now より未来のもの、リンクが空のものは除外します。
func (f *Fetcher) Fetch(ctx context.Context, url string, now time.Time) ([]Item, error) {
	parsed, err := f.parser.ParseURLWithContext(url, ctx)
	if err != nil {
		return nil, fmt.Errorf("フィードを取得できません (%s): %w", url, err)
	}
	items := make([]Item, 0, len(parsed.Items))
	for _, it := range parsed.Items {
		item := Item{Link: it.Link, Title: it.Title}
		if it.PublishedParsed != nil {
			item.PublishedAt = *it.PublishedParsed
		}
		items = append(items, item)
	}
	return Normalize(items, now, f.logger), nil
}

// Normalize は src のリンク・タイトル・公開日時を正規化して ID を設定し、
// now 時点で登録してよいアイテムを返します。src の ID は無視します。
// 公開日時がゼロ値のもの、公開日時が now より未来のもの、リンクが空のものは除外します。
func Normalize(src []Item, now time.Time, logger *slog.Logger) []Item {
	items := make([]Item, 0, len(src))
	for _, it := range src {
		link := NormalizeLink(it.Link)
		switch {
		case link == "":
			logger.Warn("リンクの無いアイテムを無視します", "title", it.Title)
			continue
		case it.PublishedAt.IsZero():
			logger.Warn("公開日時の無いアイテムを無視します", "link", link)
			continue
		case it.PublishedAt.After(now):
			// 未来日時を登録すると「前回の最新より古いものは処理済み」の基準が未来にずれ、
			// 以降の新着をすべて取りこぼすため除外する。日時が過ぎれば改めて登録される。
			logger.Warn("公開日時が未来のアイテムを無視します", "link", link, "published_at", it.PublishedAt)
			continue
		}
		items = append(items, Item{
			ID:          ItemID(link),
			Link:        link,
			Title:       strings.TrimSpace(it.Title),
			PublishedAt: it.PublishedAt.UTC(),
		})
	}
	return items
}

// NormalizeLink はリンクの前後の空白とフラグメント（#以降）を取り除きます。
func NormalizeLink(link string) string {
	link = strings.TrimSpace(link)
	if i := strings.IndexByte(link, '#'); i >= 0 {
		link = link[:i]
	}
	return link
}

// ItemID は正規化済みのリンクからアイテムIDを計算します。
func ItemID(normalizedLink string) string {
	sum := sha256.Sum256([]byte(normalizedLink))
	return hex.EncodeToString(sum[:])
}
