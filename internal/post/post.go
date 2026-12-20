// Package post は Mastodon への投稿本文の組み立てと投稿を行います。
package post

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-mastodon"

	"github.com/kotet/mic-summary-bot/internal/queue"
)

// requestTimeout は Mastodon への1リクエストあたりの時間制限です。
// サーバーが応答しない場合に処理サイクル全体が止まらないようにします。
const requestTimeout = 60 * time.Second

// urlLength は Mastodon が URL 1つを数えるときの文字数です（URLの実際の長さによらない）。
const urlLength = 23

var urlPattern = regexp.MustCompile(`https?://\S+`)

// Content は投稿本文の材料です。
type Content struct {
	Title   string
	Summary string
	Link    string
	// Footer は末尾に付ける文言です。空なら付けません。
	Footer string
}

// Compose は投稿本文を組み立てます。
//
// 形式は「タイトル、空行、要約、空行、リンク、フッター」です。
// タイトルと要約は外部の資料から来る信頼できない文字列のため、@ を全角の ＠ に置き換えて
// 意図しないメンションを防ぎます。
// Mastodon の数え方（URL は23文字）で maxChars を超える場合は、要約の末尾を切り詰めて「…」を付けます。
// 要約を空にしても収まらない場合は要約を省き、タイトルを切り詰めます。
// それでも収まらない場合（リンクとフッターだけで超える場合）はエラーを返します。
func Compose(c Content, maxChars int) (string, error) {
	title := Sanitize(strings.TrimSpace(c.Title))
	summary := Sanitize(strings.TrimSpace(c.Summary))
	link := strings.TrimSpace(c.Link)
	footer := strings.TrimSpace(c.Footer)

	build := func(title, summary string) string {
		var b strings.Builder
		if title != "" {
			b.WriteString(title)
			b.WriteString("\n\n")
		}
		if summary != "" {
			b.WriteString(summary)
			b.WriteString("\n\n")
		}
		b.WriteString(link)
		if footer != "" {
			b.WriteString("\n")
			b.WriteString(footer)
		}
		return b.String()
	}

	text := build(title, summary)
	if Count(text) <= maxChars {
		return text, nil
	}
	// 要約以外の部分（区切りの空行を含む）が占める文字数から、要約に使える文字数を求める。
	if summary != "" {
		budget := maxChars - Count(build(title, "")) - utf8.RuneCountInString("\n\n")
		if budget >= 2 {
			return build(title, queue.TruncateRunes(summary, budget)), nil
		}
	}
	budget := maxChars - Count(build("", "")) - utf8.RuneCountInString("\n\n")
	if budget >= 2 {
		return build(queue.TruncateRunes(title, budget), ""), nil
	}
	return "", fmt.Errorf("リンクとフッターだけで %d 文字を超えるため投稿できません", maxChars)
}

// Count は Mastodon の数え方で文字数を数えます。URL は長さによらず23文字とします。
func Count(text string) int {
	n := utf8.RuneCountInString(text)
	for _, u := range urlPattern.FindAllString(text, -1) {
		n += urlLength - utf8.RuneCountInString(u)
	}
	return n
}

// Sanitize は @ を全角の ＠ に置き換え、メンションとして解釈されないようにします。
func Sanitize(s string) string { return strings.ReplaceAll(s, "@", "＠") }

// Poster は投稿本文を投稿し、投稿IDを返します。
type Poster interface {
	Post(ctx context.Context, text string) (statusID string, err error)
}

// MastodonPoster は Mastodon に投稿する Poster です。
type MastodonPoster struct {
	client     *mastodon.Client
	visibility string
}

// NewMastodonPoster は MastodonPoster を作成します。visibility は public / unlisted / private / direct のいずれかです。
func NewMastodonPoster(instanceURL, accessToken, visibility string) *MastodonPoster {
	client := mastodon.NewClient(&mastodon.Config{
		Server:      instanceURL,
		AccessToken: accessToken,
	})
	// NewClient は時間制限の無い http.DefaultClient の複製を使うため、時間制限を設定する。
	client.Timeout = requestTimeout
	return &MastodonPoster{
		client:     client,
		visibility: visibility,
	}
}

// Post は日本語の投稿として text を投稿します。
func (p *MastodonPoster) Post(ctx context.Context, text string) (string, error) {
	st, err := p.client.PostStatus(ctx, &mastodon.Toot{
		Status:     text,
		Visibility: p.visibility,
		Language:   "ja",
	})
	if err != nil {
		return "", err
	}
	return string(st.ID), nil
}
