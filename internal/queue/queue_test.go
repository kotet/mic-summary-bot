package queue

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testID = strings.Repeat("a", 64)

func TestParseResult(t *testing.T) {
	long := strings.Repeat("あ", MaxSummaryRunes+10)
	cases := []struct {
		name    string
		json    string
		wantErr bool
		check   func(*testing.T, *Result)
	}{
		{"summarize", `{"schema_version":1,"id":"` + testID + `","attempt":1,"decision":"summarize","summary":"  要約です。 "}`, false,
			func(t *testing.T, r *Result) {
				if r.Summary != "要約です。" {
					t.Errorf("Summary = %q", r.Summary)
				}
			}},
		{"long summary is truncated", `{"schema_version":1,"id":"` + testID + `","attempt":1,"decision":"summarize","summary":"` + long + `"}`, false,
			func(t *testing.T, r *Result) {
				if n := len([]rune(r.Summary)); n != MaxSummaryRunes || !strings.HasSuffix(r.Summary, "…") {
					t.Errorf("切り詰められていません: %d 文字", n)
				}
			}},
		{"skip clears summary", `{"schema_version":1,"id":"` + testID + `","attempt":2,"decision":"skip","summary":"x"}`, false,
			func(t *testing.T, r *Result) {
				if r.Summary != "" {
					t.Errorf("Summary = %q", r.Summary)
				}
			}},
		{"empty summary", `{"schema_version":1,"id":"` + testID + `","attempt":1,"decision":"summarize","summary":" "}`, true, nil},
		{"bad decision", `{"schema_version":1,"id":"` + testID + `","attempt":1,"decision":"maybe"}`, true, nil},
		{"id mismatch", `{"schema_version":1,"id":"` + strings.Repeat("b", 64) + `","attempt":1,"decision":"skip"}`, true, nil},
		{"bad schema", `{"schema_version":2,"id":"` + testID + `","attempt":1,"decision":"skip"}`, true, nil},
		{"bad attempt", `{"schema_version":1,"id":"` + testID + `","attempt":0,"decision":"skip"}`, true, nil},
		{"broken json", `{`, true, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := ParseResult(testID, []byte(c.json))
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if c.check != nil {
				c.check(t, r)
			}
		})
	}
}

func TestDirRoundTrip(t *testing.T) {
	root := t.TempDir()
	d := NewDir(root)

	// 結果ディレクトリが無くてもエラーにしない
	if files, err := d.ReadResults(); err != nil || len(files) != 0 {
		t.Fatalf("ReadResults = %v, %v", files, err)
	}

	req := &Request{SchemaVersion: SchemaVersion, ID: testID, Attempt: 2, Link: "https://example.com/", Title: "t",
		PublishedAt: time.Now(), EnqueuedAt: time.Now(), RecentTitles: []string{}}
	if err := d.WriteRequest(req); err != nil {
		t.Fatal(err)
	}
	attempt, ok, err := d.ReadRequestAttempt(testID)
	if err != nil || !ok || attempt != 2 {
		t.Fatalf("ReadRequestAttempt = %d, %v, %v", attempt, ok, err)
	}
	if err := os.WriteFile(filepath.Join(d.QueueDir(), ".gitkeep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ids, err := d.ListRequestIDs()
	if err != nil || len(ids) != 1 || ids[0] != testID {
		t.Fatalf("ListRequestIDs = %v, %v", ids, err)
	}

	if err := os.MkdirAll(d.ResultsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.ResultsDir(), testID+".json"), []byte(`{"broken"`), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := d.ReadResults()
	if err != nil || len(files) != 1 || files[0].Err == nil {
		t.Fatalf("壊れた結果ファイルが ResultFile.Err で報告されていません: %+v, %v", files, err)
	}

	if err := d.RemoveRequest(testID); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRequest(testID); err != nil {
		t.Fatal("存在しないファイルの削除はエラーにしない")
	}
	if _, ok, _ := d.ReadRequestAttempt(testID); ok {
		t.Fatal("削除されていません")
	}
}

func TestWriteRequestRejectsBadID(t *testing.T) {
	if err := NewDir(t.TempDir()).WriteRequest(&Request{ID: "../x"}); err == nil {
		t.Fatal("エラーになるべきです")
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := TruncateRunes("あいうえお", 5); got != "あいうえお" {
		t.Errorf("got %q", got)
	}
	if got := TruncateRunes("あいうえお", 3); got != "あい…" {
		t.Errorf("got %q", got)
	}
	if got := TruncateRunes("あいうえお", 0); got != "" {
		t.Errorf("got %q", got)
	}
}
