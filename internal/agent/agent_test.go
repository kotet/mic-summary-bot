package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kotet/mic-summary-bot/internal/config"
	"github.com/kotet/mic-summary-bot/internal/feed"
	"github.com/kotet/mic-summary-bot/internal/gitq"
	"github.com/kotet/mic-summary-bot/internal/queue"
	"github.com/kotet/mic-summary-bot/internal/store"
)

const branch = "claude/mic-queue"

type fakeFeed struct{ items []feed.Item }

func (f *fakeFeed) Fetch(ctx context.Context, url string, now time.Time) ([]feed.Item, error) {
	return f.items, nil
}

type fakePoster struct {
	texts []string
	fail  bool
}

func (p *fakePoster) Post(ctx context.Context, text string) (string, error) {
	if p.fail {
		return "", errors.New("mastodon unavailable")
	}
	p.texts = append(p.texts, text)
	return "status-1", nil
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// testEnv は bare リポジトリ（GitHub の代わり）、Pi の作業ツリー、Claude の作業ツリーを用意します。
type testEnv struct {
	agent  *Agent
	feed   *fakeFeed
	poster *fakePoster
	store  *store.Store
	bare   string
	claude string
	now    time.Time
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git がありません")
	}
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	gitRun(t, root, "init", "--quiet", "--bare", bare)

	// 仕様書 10章のセットアップ手順に相当する orphan ブランチの作成
	seed := filepath.Join(root, "seed")
	gitRun(t, root, "init", "--quiet", seed)
	gitRun(t, seed, "switch", "--quiet", "--orphan", branch)
	for _, d := range []string{"queue", "results"} {
		os.MkdirAll(filepath.Join(seed, d), 0o755)
		os.WriteFile(filepath.Join(seed, d, ".gitkeep"), nil, 0o644)
	}
	os.WriteFile(filepath.Join(seed, "README.md"), []byte("queue\n"), 0o644)
	gitRun(t, seed, "add", ".")
	gitRun(t, seed, "commit", "--quiet", "-m", "init")
	gitRun(t, seed, "push", "--quiet", bare, branch)

	pi := filepath.Join(root, "pi")
	gitRun(t, root, "clone", "--quiet", "--single-branch", "--branch", branch, bare, pi)
	claude := filepath.Join(root, "claude")
	gitRun(t, root, "clone", "--quiet", "--single-branch", "--branch", branch, bare, claude)

	cfg := config.Default()
	cfg.Mastodon.InstanceURL = "https://mastodon.example"
	cfg.Mastodon.AccessToken = "x"
	cfg.Mastodon.Footer = "自動要約です"
	cfg.Queue.MaxAttempts = 2
	cfg.Git.Workdir = pi

	st, err := store.Open(filepath.Join(root, "mic.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	repo := &gitq.Repo{Dir: pi, Remote: "origin", Branch: branch, AuthorName: "pi", AuthorEmail: "pi@example.invalid"}
	if err := repo.Check(context.Background()); err != nil {
		t.Fatal(err)
	}

	env := &testEnv{
		feed:   &fakeFeed{},
		poster: &fakePoster{},
		store:  st,
		bare:   bare,
		claude: claude,
		now:    time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
	}
	env.agent = &Agent{
		Config: &cfg,
		Store:  st,
		Dir:    queue.NewDir(pi),
		Git:    repo,
		Feed:   env.feed,
		Poster: env.poster,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return env.now },
	}
	return env
}

func (e *testEnv) cycle(t *testing.T) {
	t.Helper()
	if err := e.agent.RunCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// remoteFiles は bare リポジトリのブランチにある dir 配下のファイル名を返します（.gitkeep を除く）。
func (e *testEnv) remoteFiles(t *testing.T, dir string) []string {
	t.Helper()
	out := gitRun(t, e.bare, "ls-tree", "--name-only", branch, dir+"/")
	var names []string
	for _, l := range strings.Split(out, "\n") {
		if l != "" && !strings.HasSuffix(l, ".gitkeep") {
			names = append(names, filepath.Base(l))
		}
	}
	return names
}

// writeResult は定期タスクの代わりに結果ファイルを書いて push します。
func (e *testEnv) writeResult(t *testing.T, res queue.Result) {
	t.Helper()
	gitRun(t, e.claude, "pull", "--quiet", "--rebase")
	res.SchemaVersion = queue.SchemaVersion
	res.ProcessedAt = e.now
	data, _ := json.Marshal(res)
	if err := os.WriteFile(filepath.Join(e.claude, "results", res.ID+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, e.claude, "add", "results")
	gitRun(t, e.claude, "commit", "--quiet", "-m", "results")
	gitRun(t, e.claude, "push", "--quiet", "origin", branch)
}

func (e *testEnv) status(t *testing.T, link string) *store.Item {
	t.Helper()
	it, err := e.store.Get(context.Background(), feed.ItemID(link))
	if err != nil || it == nil {
		t.Fatalf("アイテム %s が見つかりません: %v", link, err)
	}
	return it
}

func newItem(link, title string, published time.Time) feed.Item {
	return feed.Item{ID: feed.ItemID(link), Link: link, Title: title, PublishedAt: published}
}

func TestEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	seed := newItem("https://www.soumu.go.jp/seed.html", "既存", e.now.Add(-48*time.Hour))
	a := newItem("https://www.soumu.go.jp/a.html", "検討会 @someone", e.now.Add(-time.Hour))
	b := newItem("https://www.soumu.go.jp/b.html", "報告書", e.now.Add(-time.Hour))

	// 1. 初回は既存アイテムを skipped にし、キューに入れない
	e.feed.items = []feed.Item{seed}
	e.cycle(t)
	if got := e.status(t, seed.Link).Status; got != store.StatusSkipped {
		t.Fatalf("seed: %s", got)
	}
	if files := e.remoteFiles(t, "queue"); len(files) != 0 {
		t.Fatalf("初回にキューが投入されました: %v", files)
	}

	// 2. 新着をキューに投入して push する
	e.feed.items = []feed.Item{seed, a, b}
	e.cycle(t)
	if files := e.remoteFiles(t, "queue"); len(files) != 2 {
		t.Fatalf("queue = %v", files)
	}
	var req queue.Request
	gitRun(t, e.claude, "pull", "--quiet", "--rebase")
	data, _ := os.ReadFile(filepath.Join(e.claude, "queue", a.ID+".json"))
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	if req.Attempt != 1 || req.Link != a.Link || len(req.RecentTitles) == 0 {
		t.Fatalf("キューファイルの内容が不正です: %+v", req)
	}

	// 3. 定期タスクが結果を書く: a は要約、b は未完成
	e.writeResult(t, queue.Result{ID: a.ID, Attempt: 1, Decision: queue.DecisionSummarize, Summary: "要約本文 @x"})
	e.writeResult(t, queue.Result{ID: b.ID, Attempt: 1, Decision: queue.DecisionNotReady, Reason: "資料未掲載"})
	e.cycle(t)

	if got := e.status(t, a.Link); got.Status != store.StatusPosted || got.MastodonStatusID != "status-1" {
		t.Fatalf("a: %+v", got)
	}
	if len(e.poster.texts) != 1 {
		t.Fatalf("投稿数 = %d", len(e.poster.texts))
	}
	text := e.poster.texts[0]
	if !strings.Contains(text, "検討会 ＠someone") || !strings.Contains(text, "要約本文 ＠x") ||
		!strings.Contains(text, a.Link) || !strings.HasSuffix(text, "自動要約です") || strings.Contains(text, "@") {
		t.Fatalf("投稿本文が不正です: %q", text)
	}
	if got := e.status(t, b.Link).Status; got != store.StatusAwaitingRetry {
		t.Fatalf("b: %s", got)
	}
	if q, r := e.remoteFiles(t, "queue"), e.remoteFiles(t, "results"); len(q) != 0 || len(r) != 0 {
		t.Fatalf("処理済みのファイルが残っています: queue=%v results=%v", q, r)
	}

	// 4. 再投入時刻を過ぎると試行番号2で再投入する
	e.now = e.now.Add(e.agent.Config.Queue.RetryDelay)
	e.cycle(t)
	if got := e.status(t, b.Link); got.Status != store.StatusQueued || got.Attempt != 2 {
		t.Fatalf("b: %+v", got)
	}
	if files := e.remoteFiles(t, "queue"); len(files) != 1 || files[0] != b.ID+".json" {
		t.Fatalf("queue = %v", files)
	}

	// 5. 古い試行の結果は破棄し、キューは残す
	e.writeResult(t, queue.Result{ID: b.ID, Attempt: 1, Decision: queue.DecisionSkip})
	e.cycle(t)
	if got := e.status(t, b.Link).Status; got != store.StatusQueued {
		t.Fatalf("b: %s", got)
	}
	if q, r := e.remoteFiles(t, "queue"), e.remoteFiles(t, "results"); len(q) != 1 || len(r) != 0 {
		t.Fatalf("queue=%v results=%v", q, r)
	}

	// 6. 上限（2回）に達した error は failed にする
	e.writeResult(t, queue.Result{ID: b.ID, Attempt: 2, Decision: queue.DecisionError, Reason: "通信失敗"})
	e.cycle(t)
	if got := e.status(t, b.Link).Status; got != store.StatusFailed {
		t.Fatalf("b: %s", got)
	}
}

func TestPostFailureRetriesThenFails(t *testing.T) {
	e := newTestEnv(t)
	e.agent.Config.Mastodon.MaxPostAttempts = 2
	seed := newItem("https://www.soumu.go.jp/seed.html", "既存", e.now.Add(-48*time.Hour))
	a := newItem("https://www.soumu.go.jp/a.html", "A", e.now.Add(-time.Hour))
	e.feed.items = []feed.Item{seed}
	e.cycle(t)
	e.feed.items = []feed.Item{seed, a}
	e.cycle(t)

	e.poster.fail = true
	e.writeResult(t, queue.Result{ID: a.ID, Attempt: 1, Decision: queue.DecisionSummarize, Summary: "要約"})
	e.cycle(t)
	if got := e.status(t, a.Link); got.Status != store.StatusReadyToPost || got.PostAttempts != 1 {
		t.Fatalf("a: %+v", got)
	}
	e.cycle(t)
	if got := e.status(t, a.Link).Status; got != store.StatusFailed {
		t.Fatalf("a: %s", got)
	}
}

func TestPostsOneItemPerCycle(t *testing.T) {
	e := newTestEnv(t)
	seed := newItem("https://www.soumu.go.jp/seed.html", "既存", e.now.Add(-48*time.Hour))
	a := newItem("https://www.soumu.go.jp/a.html", "A", e.now.Add(-2*time.Hour))
	b := newItem("https://www.soumu.go.jp/b.html", "B", e.now.Add(-time.Hour))
	e.feed.items = []feed.Item{seed}
	e.cycle(t)
	e.feed.items = []feed.Item{seed, a, b}
	e.cycle(t)

	e.writeResult(t, queue.Result{ID: b.ID, Attempt: 1, Decision: queue.DecisionSummarize, Summary: "要約B"})
	e.writeResult(t, queue.Result{ID: a.ID, Attempt: 1, Decision: queue.DecisionSummarize, Summary: "要約A"})

	// 1サイクル目は公開日時の古い a だけを投稿する
	e.cycle(t)
	if len(e.poster.texts) != 1 || !strings.Contains(e.poster.texts[0], "要約A") {
		t.Fatalf("投稿 = %q", e.poster.texts)
	}
	if got := e.status(t, b.Link).Status; got != store.StatusReadyToPost {
		t.Fatalf("b: %s", got)
	}

	// 2サイクル目で b を投稿する
	e.cycle(t)
	if len(e.poster.texts) != 2 || !strings.Contains(e.poster.texts[1], "要約B") {
		t.Fatalf("投稿 = %q", e.poster.texts)
	}
	if got := e.status(t, b.Link).Status; got != store.StatusPosted {
		t.Fatalf("b: %s", got)
	}
}

func TestPostFailureCountsAsTheCyclePost(t *testing.T) {
	e := newTestEnv(t)
	e.agent.Config.Mastodon.MaxPostAttempts = 2
	seed := newItem("https://www.soumu.go.jp/seed.html", "既存", e.now.Add(-48*time.Hour))
	a := newItem("https://www.soumu.go.jp/a.html", "A", e.now.Add(-2*time.Hour))
	b := newItem("https://www.soumu.go.jp/b.html", "B", e.now.Add(-time.Hour))
	e.feed.items = []feed.Item{seed}
	e.cycle(t)
	e.feed.items = []feed.Item{seed, a, b}
	e.cycle(t)
	e.writeResult(t, queue.Result{ID: a.ID, Attempt: 1, Decision: queue.DecisionSummarize, Summary: "要約A"})
	e.writeResult(t, queue.Result{ID: b.ID, Attempt: 1, Decision: queue.DecisionSummarize, Summary: "要約B"})

	// 失敗した a で1件と数え、b はこのサイクルでは試行しない
	e.poster.fail = true
	e.cycle(t)
	if got := e.status(t, a.Link); got.Status != store.StatusReadyToPost || got.PostAttempts != 1 {
		t.Fatalf("a: %+v", got)
	}
	if got := e.status(t, b.Link); got.Status != store.StatusReadyToPost || got.PostAttempts != 0 {
		t.Fatalf("b: %+v", got)
	}

	// 上限に達して a が failed になったサイクルでも b は試行しない
	e.cycle(t)
	if got := e.status(t, a.Link).Status; got != store.StatusFailed {
		t.Fatalf("a: %s", got)
	}
	if got := e.status(t, b.Link); got.Status != store.StatusReadyToPost || got.PostAttempts != 0 {
		t.Fatalf("b: %+v", got)
	}

	e.poster.fail = false
	e.cycle(t)
	if got := e.status(t, b.Link).Status; got != store.StatusPosted {
		t.Fatalf("b: %s", got)
	}
}

func TestInvalidResultAndReconcile(t *testing.T) {
	e := newTestEnv(t)
	seed := newItem("https://www.soumu.go.jp/seed.html", "既存", e.now.Add(-48*time.Hour))
	a := newItem("https://www.soumu.go.jp/a.html", "A", e.now.Add(-time.Hour))
	e.feed.items = []feed.Item{seed}
	e.cycle(t)
	e.feed.items = []feed.Item{seed, a}
	e.cycle(t)

	// Pi の作業ツリーからキューファイルが消えても、DB に合わせて作り直す
	if err := os.Remove(filepath.Join(e.agent.Config.Git.Workdir, "queue", a.ID+".json")); err != nil {
		t.Fatal(err)
	}
	// 結果待ちでないアイテムのキューファイルは削除する
	stray := strings.Repeat("f", 64)
	os.WriteFile(filepath.Join(e.agent.Config.Git.Workdir, "queue", stray+".json"), []byte("{}"), 0o644)
	e.cycle(t)
	if files := e.remoteFiles(t, "queue"); len(files) != 1 || files[0] != a.ID+".json" {
		t.Fatalf("queue = %v", files)
	}

	// 不正な結果ファイルは error と同じ扱い（試行番号1 < 上限2 なので再投入待ち）
	gitRun(t, e.claude, "pull", "--quiet", "--rebase")
	os.WriteFile(filepath.Join(e.claude, "results", a.ID+".json"), []byte(`{"schema_version":1}`), 0o644)
	gitRun(t, e.claude, "add", "results")
	gitRun(t, e.claude, "commit", "--quiet", "-m", "broken")
	gitRun(t, e.claude, "push", "--quiet", "origin", branch)
	e.cycle(t)
	if got := e.status(t, a.Link).Status; got != store.StatusAwaitingRetry {
		t.Fatalf("a: %s", got)
	}
}
