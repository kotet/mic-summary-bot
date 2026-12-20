package post

import (
	"strings"
	"testing"
)

const link = "https://www.soumu.go.jp/menu_news/s-news/01toukei08_01000325.html"

func TestComposeFits(t *testing.T) {
	text, err := Compose(Content{Title: "タイトル", Summary: "要約 @user さん", Link: link, Footer: "自動要約です"}, 500)
	if err != nil {
		t.Fatal(err)
	}
	want := "タイトル\n\n要約 ＠user さん\n\n" + link + "\n自動要約です"
	if text != want {
		t.Errorf("got %q\nwant %q", text, want)
	}
}

func TestComposeWithoutFooter(t *testing.T) {
	text, err := Compose(Content{Title: "T", Summary: "S", Link: link}, 500)
	if err != nil {
		t.Fatal(err)
	}
	if text != "T\n\nS\n\n"+link {
		t.Errorf("got %q", text)
	}
}

func TestComposeTruncatesSummary(t *testing.T) {
	text, err := Compose(Content{Title: "タイトル", Summary: strings.Repeat("あ", 1000), Link: link, Footer: "フッター"}, 200)
	if err != nil {
		t.Fatal(err)
	}
	if n := Count(text); n != 200 {
		t.Errorf("Count = %d, want 200", n)
	}
	if !strings.Contains(text, "…\n\n"+link) {
		t.Errorf("要約の末尾が切り詰められていません: %q", text)
	}
}

func TestComposeTruncatesTitle(t *testing.T) {
	text, err := Compose(Content{Title: strings.Repeat("い", 300), Summary: "要約", Link: link}, 120)
	if err != nil {
		t.Fatal(err)
	}
	if Count(text) > 120 || strings.Contains(text, "要約") {
		t.Errorf("タイトルが切り詰められていません: %q", text)
	}
}

func TestComposeImpossible(t *testing.T) {
	if _, err := Compose(Content{Title: "T", Summary: "S", Link: link, Footer: strings.Repeat("x", 200)}, 100); err == nil {
		t.Fatal("エラーになるべきです")
	}
}

func TestCountURL(t *testing.T) {
	if got := Count("a " + link); got != 2+urlLength {
		t.Errorf("Count = %d", got)
	}
}
