# mic-summary-bot

総務省のホームページ新着情報（RSS）に掲載される資料を Claude Code で要約し、Mastodon に自動投稿する Bot です。

常駐サーバーの Raspberry Pi Zero では `claude` コマンドを実行できないため、処理を2つに分けています。

- **Pi Agent**（このリポジトリの Go プログラム）：Raspberry Pi で常駐し、RSS を監視して新着を Git のキューブランチに書き出します。要約が届いたら検証して Mastodon に投稿します。
- **Claude Code の定期タスク**：毎時、キューブランチの依頼を読み、総務省のページと資料を確認して判定・要約し、結果をキューブランチに書き戻します。投稿の権限は持ちません。

```
Pi Agent ──queue/<id>.json──▶ claude/mic-queue ブランチ ──▶ Claude Code 定期タスク
   ▲                                                              │
   └────────────────────results/<id>.json◀────────────────────────┘
Pi Agent ──投稿──▶ Mastodon
```

仕様の詳細は [`docs/claude-code-bot-spec.md`](docs/claude-code-bot-spec.md)、定期タスクの手順は [`routine/INSTRUCTIONS.md`](routine/INSTRUCTIONS.md) を参照してください。

## 機能

### RSS の監視と既読管理
`https://www.soumu.go.jp/news.rdf` を `interval_minutes`（既定5分）ごとに取得し、アイテムの状態を SQLite で管理します。

- 公開日時が未来のアイテムは無視し、日時が過ぎた後の取得で改めて登録します。
- 前回までの最新の公開日時より古いアイテムは、処理済みとして登録しません。
- **初回起動時**は、その時点でフィードにあるアイテムをすべて `skipped` として登録し、投稿しません（過去分をまとめて投稿しないため）。

### キューによる要約の依頼
新着を `queue/<id>.json` としてキューブランチ `claude/mic-queue` に push します。
定期タスクは各依頼について `summarize`（要約した）/ `skip`（価値がない）/ `not_ready`（資料が未掲載）/ `error`（処理失敗）のいずれかを `results/<id>.json` に書きます。

- `not_ready` と `error` は `queue.retry_delay`（既定3時間）後に再投入し、`queue.max_attempts`（既定4回）に達したら投稿しないことを確定して ERROR ログを出します。
- `queue.stale_hours`（既定24時間）を超えて結果が届かないアイテムは WARN ログで知らせます。
- Pi Agent と定期タスクは別々のファイルだけを作成・削除するため、同時に push しても衝突しません。
- 万一 `git pull --rebase` が競合した場合は、未 push のローカルコミットを破棄してリモートに合わせ、ERROR ログを出します。キューファイルは DB をもとに作り直されます。前回の rebase が途中で止まっていた場合は、起動時に中断して元に戻します。

### Mastodon への投稿
「タイトル、要約、リンク、フッター」の形式で投稿します。

- 1回の処理サイクル（`interval_minutes`、既定5分ごと）で投稿するのは1件だけです。投稿待ちが複数あるときは、公開日時の古い順に1サイクル1件ずつ投稿します。
- 要約は外部の資料をもとに生成されるため、`@` を全角の `＠` に置き換えて意図しないメンションを防ぎます。
- URL を23文字として数え、`mastodon.max_characters`（既定500）を超える場合は要約の末尾を切り詰めます。
- Mastodon への1リクエストは60秒で打ち切ります。
- 投稿に失敗した場合は次のサイクルで再試行し、`mastodon.max_post_attempts`（既定3回）に達したら投稿しないことを確定します。

## セットアップ

### 1. キューブランチを作る
キューブランチは `main` と履歴を共有しない orphan ブランチです。リポジトリを別のディレクトリに clone して作成します。

```sh
git clone https://github.com/<owner>/mic-summary-bot.git tmp-queue && cd tmp-queue
cp routine/queue-branch-README.md /tmp/queue-README.md
git switch --orphan claude/mic-queue
mkdir queue results && touch queue/.gitkeep results/.gitkeep
cp /tmp/queue-README.md README.md
git add README.md queue results && git commit -m "Initialize queue branch"
git push -u origin claude/mic-queue
```

### 2. Raspberry Pi を準備する
1. このリポジトリへの書き込み権限付きのデプロイキーを作成し、GitHub に登録します。
2. キューブランチだけを clone します（`git.workdir` の場所に合わせます）。
   ```sh
   git clone --single-branch --branch claude/mic-queue git@github.com:<owner>/mic-summary-bot.git ./data/queue
   ```
3. 開発機でバイナリを作成し、Pi にコピーします。
   ```sh
   make build-pi   # mic-summary-bot-armv6 が作られます（Raspberry Pi Zero / Zero W 向け）
   ```
4. `config.example.yaml` を `config.yaml` にコピーして編集します。`mastodon.instance_url` と `mastodon.access_token` は必須です。
   アクセストークンは `${MASTODON_ACCESS_TOKEN}` のように環境変数で渡すことを推奨します。
5. `deploy/mic-summary-bot.service` を参考に systemd サービスとして登録します。

### 3. Claude Code の定期タスクを作る
claude.ai/code で次の設定の定期タスクを作成します。

| 項目 | 値 |
|---|---|
| 実行間隔 | 毎時（例：`7 * * * *`。毎時0分ちょうどは避ける） |
| リポジトリ | このリポジトリ |
| プロンプト | `main` ブランチの `routine/INSTRUCTIONS.md` を読み、その手順に従ってください。 |
| クラウド環境 | ネットワークを Limited にし、許可ドメインに `www.soumu.go.jp` と `soumu.go.jp` を追加 |

Mastodon の認証情報は定期タスク側に置かないでください。

## 使い方

```sh
mic-summary-bot -config config.yaml         # interval_minutes ごとに処理を繰り返す（SIGINT / SIGTERM で終了）
mic-summary-bot -config config.yaml -once   # 処理を1回だけ実行して終了する
```

## ライブラリとして使う

処理の本体は Go のライブラリとして import できます。ライブラリは処理サイクル1回分を実行するだけなので、いつ実行するかは自由に決められます。
[`cmd/mic-summary-bot/main.go`](cmd/mic-summary-bot/main.go) は、一定間隔で実行するサンプルです。

```sh
go get github.com/kotet/mic-summary-bot
```

```go
import micsummarybot "github.com/kotet/mic-summary-bot"

func run(ctx context.Context, logger *slog.Logger) error {
	cfg, err := micsummarybot.LoadConfig("config.yaml") // または DefaultConfig() の値を変更して使う
	if err != nil {
		return err
	}
	bot, err := micsummarybot.New(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer bot.Close()

	for waitNext(ctx) { // 独自の定期実行ロジック
		if err := bot.RunCycle(ctx); err != nil {
			logger.Error("処理サイクルが失敗しました", "error", err)
		}
	}
	return nil
}
```

- キューブランチの clone と Claude Code の定期タスクは、ライブラリとして使う場合も必要です（「セットアップ」参照）。
- `RunCycle` を同時に呼んでも1つずつ実行されます。ただし、同じデータベースと作業ツリーを複数の Bot やプロセスで同時に使わないでください。
- `interval_minutes` と `log.level` は実行する側のための設定です。`New` は値を検証しますが、動作には使いません。

`New` のオプションで部品を差し替えられます。

| オプション | 差し替えるもの | 補足 |
|---|---|---|
| `WithPoster` | 投稿先（既定は Mastodon） | `mastodon.instance_url` と `mastodon.access_token` は不要になります。本文の文字数とフッターには `mastodon` の設定を使います |
| `WithFeedFetcher` | RSS の取得方法（既定は `feed.url` を取得） | リンクの正規化や未来日時の除外は Bot が行います |

`internal/` 配下のパッケージは公開 API ではありません。

## 開発

```sh
make build      # 開発機向けのビルド
make build-pi   # Raspberry Pi Zero（ARMv6）向けのビルド
make test       # テスト（git コマンドが必要）
make lint       # go vet
make test-full  # integration タグ付きのテストも実行
```

`make test-full` の Mastodon 投稿テストは、環境変数 `MASTODON_INSTANCE_URL` と `MASTODON_ACCESS_TOKEN` が設定されている場合だけ、公開範囲 `direct` で実際に投稿します。設定されていなければスキップします。

## 利用規約について

Claude は Anthropic 公式の定期タスク機能の中だけで動かし、Pi Agent からは Claude を呼び出しません。
サブスクリプションの認証情報を Pi や自作スクリプトで使わないでください。詳しくは仕様書の「9. 利用規約上の制約」を参照してください。
