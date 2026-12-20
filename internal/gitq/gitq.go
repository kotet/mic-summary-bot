// Package gitq はキューブランチの作業ツリーに対する git 操作を行います。
//
// Pi Zero のメモリを考慮し、git をライブラリで再実装せず git コマンドを呼び出します。
package gitq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// commandTimeout は git コマンド1回あたりの時間制限です。
const commandTimeout = 2 * time.Minute

// ErrLocalReset は、pull --rebase が競合したため未 push のローカルコミットを破棄し、
// 作業ツリーをリモートのブランチに合わせたことを表します。
// キューファイルは DB をもとに次の投入処理で作り直されます。
var ErrLocalReset = errors.New("rebase が競合したため、未 push のローカルコミットを破棄してリモートに合わせました")

// Repo はキューブランチを clone した作業ツリーです。
type Repo struct {
	Dir         string
	Remote      string
	Branch      string
	AuthorName  string
	AuthorEmail string
}

// Check は作業ツリーが git リポジトリで、設定したブランチがチェックアウトされていることを確認します。
func (r *Repo) Check(ctx context.Context) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("git コマンドが見つかりません")
	}
	head, err := r.run(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("%s は git の作業ツリーではありません（キューブランチを clone してください）: %w", r.Dir, err)
	}
	// 前回 pull --rebase の途中でプロセスが止まった場合、HEAD がブランチから外れたままになるため中断して戻す。
	if head == "HEAD" && r.rebaseInProgress(ctx) {
		if _, err := r.run(ctx, "rebase", "--abort"); err != nil {
			return fmt.Errorf("%s で中断された rebase を元に戻せません: %w", r.Dir, err)
		}
		if head, err = r.run(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
			return err
		}
	}
	if head != r.Branch {
		return fmt.Errorf("%s でチェックアウトされているブランチが %q です（%q が必要です）", r.Dir, head, r.Branch)
	}
	if _, err := r.run(ctx, "remote", "get-url", r.Remote); err != nil {
		return fmt.Errorf("リモート %q が設定されていません: %w", r.Remote, err)
	}
	return nil
}

// Pull はリモートの変更を取り込み、ローカルのコミットをその上に rebase します。
// 通信の失敗などで pull できない場合は、手元の状態を変えずにエラーを返します。
// rebase が競合した場合は、競合したままでは以後 push できなくなるため、rebase を中断したうえで
// 未 push のローカルコミットを破棄して作業ツリーをリモートのブランチに合わせ、ErrLocalReset を返します。
func (r *Repo) Pull(ctx context.Context) error {
	_, err := r.run(ctx, "pull", "--rebase", "--quiet", r.Remote, r.Branch)
	if err == nil {
		return nil
	}
	if !r.rebaseInProgress(ctx) {
		return err
	}
	if _, aerr := r.run(ctx, "rebase", "--abort"); aerr != nil {
		return errors.Join(err, aerr)
	}
	if _, rerr := r.run(ctx, "reset", "--hard", "--quiet", r.Remote+"/"+r.Branch); rerr != nil {
		return errors.Join(err, rerr)
	}
	return fmt.Errorf("%w: %v", ErrLocalReset, err)
}

// CommitAll は paths 配下の変更（追加・削除を含む）をすべてステージし、変更があればコミットします。
// コミットしたかどうかを返します。
func (r *Repo) CommitAll(ctx context.Context, message string, paths ...string) (bool, error) {
	args := append([]string{"add", "--all", "--"}, paths...)
	if _, err := r.run(ctx, args...); err != nil {
		return false, err
	}
	// 差分が無ければ終了コード0、あれば1を返す。
	if _, err := r.run(ctx, "diff", "--cached", "--quiet"); err == nil {
		return false, nil
	}
	if _, err := r.run(ctx,
		"-c", "user.name="+r.AuthorName,
		"-c", "user.email="+r.AuthorEmail,
		"commit", "--quiet", "--no-verify", "-m", message); err != nil {
		return false, err
	}
	return true, nil
}

// Ahead はリモートに push していないローカルのコミットがあるかを返します。
func (r *Repo) Ahead(ctx context.Context) (bool, error) {
	out, err := r.run(ctx, "rev-list", "--count", r.Remote+"/"+r.Branch+"..HEAD")
	if err != nil {
		return false, err
	}
	return out != "0", nil
}

// Push はローカルのコミットをリモートのブランチに push します。force push はしません。
func (r *Repo) Push(ctx context.Context) error {
	_, err := r.run(ctx, "push", "--quiet", r.Remote, "HEAD:refs/heads/"+r.Branch)
	return err
}

func (r *Repo) rebaseInProgress(ctx context.Context) bool {
	for _, name := range []string{"rebase-merge", "rebase-apply"} {
		p, err := r.run(ctx, "rev-parse", "--git-path", name)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(r.Dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func (r *Repo) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Dir
	// 認証情報の入力待ちで止まらないようにする。
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
