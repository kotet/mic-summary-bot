# claude/mic-queue

mic-summary-bot のキューブランチです。Raspberry Pi 上の Pi Agent と Claude Code の定期タスクが、
このブランチを介して非同期に連携します。人が手で編集することは想定していません。

- `queue/<id>.json`：処理依頼。Pi Agent だけが作成・削除します。
- `results/<id>.json`：処理結果。定期タスクが作成し、Pi Agent が取り込んだ後に削除します。

仕様は `main` ブランチの `docs/claude-code-bot-spec.md`、定期タスクの手順は `routine/INSTRUCTIONS.md` を参照してください。
