//go:build integration

package post

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestMastodonPosterIntegration は実際の Mastodon に公開範囲 direct で投稿します。
// MASTODON_INSTANCE_URL と MASTODON_ACCESS_TOKEN が無ければスキップします。
func TestMastodonPosterIntegration(t *testing.T) {
	url, token := os.Getenv("MASTODON_INSTANCE_URL"), os.Getenv("MASTODON_ACCESS_TOKEN")
	if url == "" || token == "" {
		t.Skip("MASTODON_INSTANCE_URL と MASTODON_ACCESS_TOKEN が設定されていません")
	}
	p := NewMastodonPoster(url, token, "direct")
	id, err := p.Post(context.Background(), "mic-summary-bot の統合テスト "+time.Now().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("投稿IDが空です")
	}
}
