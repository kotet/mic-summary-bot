package feed

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFetchFiltersItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "testdata/news.rdf")
	}))
	defer srv.Close()

	f := NewFetcher(slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	items, err := f.Fetch(context.Background(), srv.URL, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("未来日時と日付なしのアイテムが除外されていません: %+v", items)
	}
	got := items[0]
	wantLink := "https://www.soumu.go.jp/menu_news/a.html"
	if got.Link != wantLink {
		t.Errorf("Link = %q, want %q", got.Link, wantLink)
	}
	if got.ID != ItemID(wantLink) {
		t.Errorf("ID が正規化後のリンクから計算されていません")
	}
	if got.Title != "検討会（第1回）の開催" {
		t.Errorf("Title = %q", got.Title)
	}
	if want := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC); !got.PublishedAt.Equal(want) || got.PublishedAt.Location() != time.UTC {
		t.Errorf("PublishedAt = %v, want %v (UTC)", got.PublishedAt, want)
	}
}

func TestFetchError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	f := NewFetcher(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := f.Fetch(context.Background(), srv.URL, time.Now()); err == nil {
		t.Fatal("エラーになるべきです")
	}
}

func TestNormalizeLink(t *testing.T) {
	cases := map[string]string{
		" https://example.com/a.html#x ": "https://example.com/a.html",
		"https://example.com/a.html":     "https://example.com/a.html",
		"   ":                            "",
		"#only":                          "",
	}
	for in, want := range cases {
		if got := NormalizeLink(in); got != want {
			t.Errorf("NormalizeLink(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestItemIDFormat(t *testing.T) {
	id := ItemID("https://example.com/")
	if len(id) != 64 {
		t.Fatalf("len = %d", len(id))
	}
	if id != ItemID("https://example.com/") {
		t.Fatal("同じリンクから同じIDにならない")
	}
}
