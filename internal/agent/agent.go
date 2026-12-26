// Package agent は Pi Agent の処理サイクルを実装します。
//
// 1回の処理サイクルは次の順に進みます（docs/claude-code-bot-spec.md 5.2）。
//
//  1. 同期: キューブランチを pull --rebase する
//  2. 結果取込: results/*.json を検証して DB に反映し、対応するキューと結果のファイルを削除する
//  3. 投稿: 投稿待ちのアイテムのうち最も古い1件を Mastodon に投稿する
//  4. RSS取得: 新着を DB に登録する
//  5. 投入: 新着と再投入時刻を過ぎたアイテムをキューに書き出す（DB とキューファイルのずれも直す）
//  6. 監視: 長時間結果が来ないアイテムを警告する
//  7. 反映: 変更をまとめてコミットし push する
//
// DB を正とし、ファイルの操作は DB を更新した後に行います。途中で失敗しても、
// 次のサイクルで DB に合わせてファイルが整えられます。
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/kotet/mic-summary-bot/internal/config"
	"github.com/kotet/mic-summary-bot/internal/feed"
	"github.com/kotet/mic-summary-bot/internal/gitq"
	"github.com/kotet/mic-summary-bot/internal/post"
	"github.com/kotet/mic-summary-bot/internal/queue"
	"github.com/kotet/mic-summary-bot/internal/store"
)

// Git はキューブランチの作業ツリーに対する操作です。
type Git interface {
	Pull(ctx context.Context) error
	CommitAll(ctx context.Context, message string, paths ...string) (bool, error)
	Ahead(ctx context.Context) (bool, error)
	Push(ctx context.Context) error
}

// FeedFetcher は RSS フィードを取得します。
type FeedFetcher interface {
	Fetch(ctx context.Context, url string, now time.Time) ([]feed.Item, error)
}

// Agent は Pi Agent の処理サイクルを実行します。
type Agent struct {
	Config *config.Config
	Store  *store.Store
	Dir    *queue.Dir
	Git    Git
	Feed   FeedFetcher
	Poster post.Poster
	Logger *slog.Logger
	// Now は現在時刻を返します。nil なら time.Now を使います。
	Now func() time.Time
}

// cycleStats は1サイクルで行った変更の件数です。コミットメッセージに使います。
type cycleStats struct {
	ingested int
	enqueued int
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// RunCycle は処理サイクルを1回実行します。
// 通信の失敗など次のサイクルで回復しうるエラーはログに出して処理を続け、
// DB やファイルの操作に失敗した場合はエラーを返します。
func (a *Agent) RunCycle(ctx context.Context) error {
	now := a.now()
	var stats cycleStats

	// git add にディレクトリが必要なため、誤って削除されていても作り直す。
	for _, dir := range []string{a.Dir.QueueDir(), a.Dir.ResultsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	// 前回のサイクルが途中で止まり、未コミットの変更が残っている場合に備えて先にコミットする。
	// 作業ツリーが汚れたままだと pull --rebase ができないため。
	if _, err := a.Git.CommitAll(ctx, "pi-agent: 前回の未コミットの変更", "queue", "results"); err != nil {
		return fmt.Errorf("未コミットの変更をコミットできません: %w", err)
	}
	if err := a.Git.Pull(ctx); errors.Is(err, gitq.ErrLocalReset) {
		// 結果ファイルの削除やキューファイルの書き出しが失われるが、DB を正として
		// 結果の取り込みとキューファイルの整合処理で整えられる。
		a.Logger.Error("キューブランチの pull で競合が起きたため、リモートの状態に合わせて処理を続けます", "error", err)
	} else if err != nil {
		a.Logger.Warn("キューブランチを pull できません。手元の状態のまま処理を続けます", "error", err)
	}

	n, err := a.ingestResults(ctx, now)
	if err != nil {
		return fmt.Errorf("結果の取り込みに失敗しました: %w", err)
	}
	stats.ingested = n

	if err := a.postReady(ctx, now); err != nil {
		return fmt.Errorf("投稿処理に失敗しました: %w", err)
	}

	if err := a.fetchFeed(ctx, now); err != nil {
		return err
	}

	n, err = a.enqueue(ctx, now)
	if err != nil {
		return fmt.Errorf("キューへの投入に失敗しました: %w", err)
	}
	stats.enqueued = n

	if err := a.warnStale(ctx, now); err != nil {
		return err
	}

	return a.publish(ctx, stats)
}

// ingestResults は結果ファイルを DB に反映し、取り込んだ件数を返します。
func (a *Agent) ingestResults(ctx context.Context, now time.Time) (int, error) {
	files, err := a.Dir.ReadResults()
	if err != nil {
		return 0, err
	}
	ingested := 0
	for _, f := range files {
		log := a.Logger.With("id", f.ID)
		item, err := a.Store.Get(ctx, f.ID)
		if err != nil {
			return ingested, err
		}
		if item == nil || item.Status != store.StatusQueued {
			log.Warn("結果待ちのアイテムが無いため、結果ファイルを破棄します")
			if err := a.Dir.RemoveResult(f.ID); err != nil {
				return ingested, err
			}
			continue
		}
		log = log.With("link", item.Link, "attempt", item.Attempt)

		switch {
		case f.Err != nil:
			log.Warn("結果ファイルが不正なため error として扱います", "error", f.Err)
			if err := a.retryOrFail(ctx, item, "結果ファイルが不正: "+f.Err.Error(), now); err != nil {
				return ingested, err
			}
		case f.Result.Attempt != item.Attempt:
			log.Warn("古い試行の結果ファイルを破棄します", "result_attempt", f.Result.Attempt)
			if err := a.Dir.RemoveResult(f.ID); err != nil {
				return ingested, err
			}
			continue
		default:
			if err := a.applyResult(ctx, item, f.Result, now); err != nil {
				return ingested, err
			}
		}
		if err := a.Dir.RemoveRequest(f.ID); err != nil {
			return ingested, err
		}
		if err := a.Dir.RemoveResult(f.ID); err != nil {
			return ingested, err
		}
		ingested++
	}
	return ingested, nil
}

func (a *Agent) applyResult(ctx context.Context, item *store.Item, res *queue.Result, now time.Time) error {
	log := a.Logger.With("id", item.ID, "link", item.Link, "decision", res.Decision)
	switch res.Decision {
	case queue.DecisionSummarize:
		log.Info("要約を受け取りました", "title", item.Title)
		return a.Store.MarkReadyToPost(ctx, item.ID, res.Summary, res.Reason, now)
	case queue.DecisionSkip:
		log.Info("要約の対象外と判定されました", "title", item.Title, "reason", res.Reason)
		return a.Store.MarkSkipped(ctx, item.ID, res.Reason, now)
	case queue.DecisionNotReady, queue.DecisionError:
		return a.retryOrFail(ctx, item, fmt.Sprintf("%s: %s", res.Decision, res.Reason), now)
	default:
		// queue.ParseResult が検証済みのため到達しない。
		return fmt.Errorf("未知の decision です: %q", res.Decision)
	}
}

// retryOrFail は試行番号が上限未満なら再投入待ちに、上限に達していれば failed にします。
func (a *Agent) retryOrFail(ctx context.Context, item *store.Item, reason string, now time.Time) error {
	log := a.Logger.With("id", item.ID, "link", item.Link, "attempt", item.Attempt, "reason", reason)
	if item.Attempt >= a.Config.Queue.MaxAttempts {
		log.Error("再試行の上限に達したため、このアイテムは投稿しません", "title", item.Title)
		return a.Store.MarkFailed(ctx, item.ID, reason, now)
	}
	next := now.Add(a.Config.Queue.RetryDelay)
	log.Warn("後で再投入します", "next_enqueue_at", next)
	return a.Store.MarkAwaitingRetry(ctx, item.ID, reason, next, now)
}

// postReady は投稿待ちのアイテムのうち、公開日時が最も古い1件を投稿します。
// まとめて投稿してタイムラインを埋めないよう、1サイクルで Mastodon に送るのは成否を問わず1件だけで、
// 残りは次のサイクル以降に1件ずつ投稿します。
// 本文を組み立てられないアイテムは Mastodon に送らずに failed とするため1件に数えず、次のアイテムに進みます。
func (a *Agent) postReady(ctx context.Context, now time.Time) error {
	items, err := a.Store.ListByStatus(ctx, store.StatusReadyToPost)
	if err != nil {
		return err
	}
	mc := a.Config.Mastodon
	for _, item := range items {
		log := a.Logger.With("id", item.ID, "link", item.Link)
		text, err := post.Compose(post.Content{
			Title:   item.Title,
			Summary: item.Summary,
			Link:    item.Link,
			Footer:  mc.Footer,
		}, mc.MaxCharacters)
		if err != nil {
			log.Error("投稿本文を組み立てられないため、このアイテムは投稿しません", "error", err)
			if err := a.Store.MarkFailed(ctx, item.ID, "投稿本文を組み立てられない: "+err.Error(), now); err != nil {
				return err
			}
			continue
		}
		statusID, err := a.Poster.Post(ctx, text)
		if err != nil {
			n, rerr := a.Store.RecordPostFailure(ctx, item.ID, now)
			if rerr != nil {
				return rerr
			}
			if n >= mc.MaxPostAttempts {
				log.Error("投稿の失敗が上限に達したため、このアイテムは投稿しません", "error", err, "post_attempts", n)
				return a.Store.MarkFailed(ctx, item.ID, "投稿失敗: "+err.Error(), now)
			}
			log.Warn("投稿に失敗しました。次のサイクルで再試行します", "error", err, "post_attempts", n)
			return nil
		}
		log.Info("投稿しました", "title", item.Title, "status_id", statusID)
		// 投稿は済んでいるため、終了シグナルでキャンセルされても記録は完了させる。
		// 記録できないと次のサイクルで同じ内容を再投稿してしまう。
		if err := a.Store.MarkPosted(context.WithoutCancel(ctx), item.ID, statusID, now); err != nil {
			log.Error("投稿済みであることを記録できません。再投稿される可能性があります", "error", err, "status_id", statusID)
			return err
		}
		return nil
	}
	return nil
}

// fetchFeed は RSS を取得して DB に登録します。取得の失敗は警告にとどめます。
func (a *Agent) fetchFeed(ctx context.Context, now time.Time) error {
	items, err := a.Feed.Fetch(ctx, a.Config.Feed.URL, now)
	if err != nil {
		a.Logger.Warn("RSS フィードを取得できません", "error", err)
		return nil
	}
	added, err := a.Store.RegisterFeedItems(ctx, items, now)
	if err != nil {
		return fmt.Errorf("アイテムを登録できません: %w", err)
	}
	if added > 0 {
		a.Logger.Info("新着アイテムを登録しました", "count", added)
	}
	return nil
}

// enqueue は新着と再投入時刻を過ぎたアイテムをキューに書き出し、投入した件数を返します。
// あわせて、queued のアイテムのキューファイルが欠けていれば作り直し、
// queued でないアイテムのキューファイルが残っていれば削除します。
func (a *Agent) enqueue(ctx context.Context, now time.Time) (int, error) {
	queued, err := a.Store.ListByStatus(ctx, store.StatusQueued)
	if err != nil {
		return 0, err
	}
	if err := a.reconcile(ctx, queued); err != nil {
		return 0, err
	}

	newItems, err := a.Store.ListByStatus(ctx, store.StatusNew)
	if err != nil {
		return 0, err
	}
	retries, err := a.Store.ListDueRetries(ctx, now)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, item := range append(newItems, retries...) {
		attempt := item.Attempt + 1
		if err := a.Store.MarkQueued(ctx, item.ID, attempt, now); err != nil {
			return count, err
		}
		item.Attempt, item.EnqueuedAt = attempt, now
		if err := a.writeRequest(ctx, &item); err != nil {
			return count, err
		}
		a.Logger.Info("キューに投入しました", "id", item.ID, "link", item.Link, "title", item.Title, "attempt", attempt)
		count++
	}
	return count, nil
}

func (a *Agent) reconcile(ctx context.Context, queued []store.Item) error {
	want := make(map[string]bool, len(queued))
	for _, item := range queued {
		want[item.ID] = true
		attempt, ok, err := a.Dir.ReadRequestAttempt(item.ID)
		if err == nil && ok && attempt == item.Attempt {
			continue
		}
		a.Logger.Warn("キューファイルが DB と一致しないため作り直します", "id", item.ID, "error", err)
		if err := a.writeRequest(ctx, &item); err != nil {
			return err
		}
	}
	ids, err := a.Dir.ListRequestIDs()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if want[id] {
			continue
		}
		a.Logger.Warn("結果待ちでないアイテムのキューファイルを削除します", "id", id)
		if err := a.Dir.RemoveRequest(id); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) writeRequest(ctx context.Context, item *store.Item) error {
	titles, err := a.Store.RecentTitles(ctx, item, a.Config.Queue.RecentTitlesCount)
	if err != nil {
		return err
	}
	return a.Dir.WriteRequest(&queue.Request{
		SchemaVersion: queue.SchemaVersion,
		ID:            item.ID,
		Attempt:       item.Attempt,
		Link:          item.Link,
		Title:         item.Title,
		PublishedAt:   item.PublishedAt,
		EnqueuedAt:    item.EnqueuedAt,
		RecentTitles:  titles,
	})
}

func (a *Agent) warnStale(ctx context.Context, now time.Time) error {
	limit := time.Duration(a.Config.Queue.StaleHours) * time.Hour
	items, err := a.Store.ListStaleQueued(ctx, now.Add(-limit))
	if err != nil {
		return err
	}
	for _, item := range items {
		a.Logger.Warn("長時間結果が届いていません。定期タスクが動いているか確認してください",
			"id", item.ID, "link", item.Link, "enqueued_at", item.EnqueuedAt)
	}
	return nil
}

// publish は変更をコミットし、未 push のコミットがあれば push します。push の失敗は警告にとどめます。
func (a *Agent) publish(ctx context.Context, stats cycleStats) error {
	msg := fmt.Sprintf("pi-agent: 結果取込 %d件, キュー投入 %d件", stats.ingested, stats.enqueued)
	if _, err := a.Git.CommitAll(ctx, msg, "queue", "results"); err != nil {
		return fmt.Errorf("コミットできません: %w", err)
	}
	ahead, err := a.Git.Ahead(ctx)
	if err != nil {
		a.Logger.Warn("push が必要か判定できません", "error", err)
		return nil
	}
	if !ahead {
		return nil
	}
	if err := a.Git.Push(ctx); err != nil {
		a.Logger.Warn("push できません。次のサイクルで再試行します", "error", err)
	}
	return nil
}
