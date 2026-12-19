// Package queue はキューブランチ上のキューファイル（queue/<id>.json）と
// 結果ファイル（results/<id>.json）の形式と読み書きを扱います。
//
// Pi Agent はキューファイルの作成・削除と結果ファイルの削除のみを行い、
// 結果ファイルを作成するのは Claude Code の定期タスクです。
package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// SchemaVersion はキューファイルと結果ファイルの形式のバージョンです。
const SchemaVersion = 1

// MaxSummaryRunes は要約本文の上限文字数です。
const MaxSummaryRunes = 500

const (
	queueDirName   = "queue"
	resultsDirName = "results"
)

// Request はキューファイルの内容です。
type Request struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"id"`
	Attempt       int       `json:"attempt"`
	Link          string    `json:"link"`
	Title         string    `json:"title"`
	PublishedAt   time.Time `json:"published_at"`
	EnqueuedAt    time.Time `json:"enqueued_at"`
	RecentTitles  []string  `json:"recent_titles"`
}

// Decision は結果ファイルの判定です。
type Decision string

const (
	// DecisionSummarize は要約する価値があり、要約を作成したことを表します。
	DecisionSummarize Decision = "summarize"
	// DecisionSkip は要約する価値がないことを表します。
	DecisionSkip Decision = "skip"
	// DecisionNotReady はページや資料がまだ公開されていないことを表します。
	DecisionNotReady Decision = "not_ready"
	// DecisionError は取得失敗などで処理できなかったことを表します。
	DecisionError Decision = "error"
)

// Source は定期タスクが参照した資料です。
type Source struct {
	URL  string `json:"url"`
	Used bool   `json:"used"`
	Note string `json:"note"`
}

// Result は結果ファイルの内容です。
type Result struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"id"`
	Attempt       int       `json:"attempt"`
	Decision      Decision  `json:"decision"`
	Summary       string    `json:"summary"`
	Reason        string    `json:"reason"`
	Sources       []Source  `json:"sources"`
	ProcessedAt   time.Time `json:"processed_at"`
}

// ResultFile は読み込んだ結果ファイルです。
type ResultFile struct {
	// ID はファイル名から得たアイテムIDです。
	ID string
	// Result は解析済みの内容です。Err が nil でないときは nil です。
	Result *Result
	// Err は解析や検証に失敗した理由です。
	Err error
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidID は id がアイテムIDの形式（16進64文字）かを返します。
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Dir はキューブランチの作業ツリーです。
type Dir struct {
	root string
}

// NewDir は作業ツリー root を扱う Dir を返します。
func NewDir(root string) *Dir { return &Dir{root: root} }

// QueueDir は queue/ ディレクトリのパスを返します。
func (d *Dir) QueueDir() string { return filepath.Join(d.root, queueDirName) }

// ResultsDir は results/ ディレクトリのパスを返します。
func (d *Dir) ResultsDir() string { return filepath.Join(d.root, resultsDirName) }

func (d *Dir) queuePath(id string) string  { return filepath.Join(d.QueueDir(), id+".json") }
func (d *Dir) resultPath(id string) string { return filepath.Join(d.ResultsDir(), id+".json") }

// WriteRequest はキューファイルを書き出します。既存のファイルは上書きします。
func (d *Dir) WriteRequest(req *Request) error {
	if !ValidID(req.ID) {
		return fmt.Errorf("不正なアイテムIDです: %q", req.ID)
	}
	if err := os.MkdirAll(d.QueueDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(d.queuePath(req.ID), append(data, '\n'))
}

// ReadRequestAttempt はキューファイルの試行番号を返します。ファイルが無ければ ok=false です。
func (d *Dir) ReadRequestAttempt(id string) (attempt int, ok bool, err error) {
	data, err := os.ReadFile(d.queuePath(id))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var req Request
	if err := json.Unmarshal(data, &req); err != nil {
		return 0, true, fmt.Errorf("キューファイルを解析できません (%s): %w", id, err)
	}
	return req.Attempt, true, nil
}

// RemoveRequest はキューファイルを削除します。ファイルが無くてもエラーにしません。
func (d *Dir) RemoveRequest(id string) error { return removeIfExists(d.queuePath(id)) }

// RemoveResult は結果ファイルを削除します。ファイルが無くてもエラーにしません。
func (d *Dir) RemoveResult(id string) error { return removeIfExists(d.resultPath(id)) }

// ListRequestIDs は queue/ にあるキューファイルのアイテムIDを返します。
// アイテムIDの形式でないファイル（.gitkeep など）は無視します。
func (d *Dir) ListRequestIDs() ([]string, error) { return listIDs(d.QueueDir()) }

// ListResultIDs は results/ にある結果ファイルのアイテムIDを返します。
// アイテムIDの形式でないファイル（.gitkeep など）は無視します。
func (d *Dir) ListResultIDs() ([]string, error) { return listIDs(d.ResultsDir()) }

// ReadResults は results/ の結果ファイルをすべて読み込み、形式を検証します。
// 個々のファイルの問題は ResultFile.Err に入れ、全体としてはエラーにしません。
func (d *Dir) ReadResults() ([]ResultFile, error) {
	ids, err := d.ListResultIDs()
	if err != nil {
		return nil, err
	}
	files := make([]ResultFile, 0, len(ids))
	for _, id := range ids {
		data, err := os.ReadFile(d.resultPath(id))
		if err != nil {
			files = append(files, ResultFile{ID: id, Err: err})
			continue
		}
		res, err := ParseResult(id, data)
		files = append(files, ResultFile{ID: id, Result: res, Err: err})
	}
	return files, nil
}

// ParseResult は結果ファイルの内容を解析し、形式を検証します。
// id はファイル名から得たアイテムIDです。
//
// 検証するのは Pi Agent の動作に必要な項目（schema_version, id, attempt, decision, summary）です。
// reason, sources, processed_at はログ用の情報として扱い、欠けていても失敗にしません。
// 要約が MaxSummaryRunes を超える場合は失敗にせず、末尾を切り詰めます。
func ParseResult(id string, data []byte) (*Result, error) {
	var res Result
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("JSON として解析できません: %w", err)
	}
	if res.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("schema_version が %d ではありません: %d", SchemaVersion, res.SchemaVersion)
	}
	if res.ID != id {
		return nil, fmt.Errorf("id %q がファイル名と一致しません", res.ID)
	}
	if res.Attempt < 1 {
		return nil, fmt.Errorf("attempt が不正です: %d", res.Attempt)
	}
	switch res.Decision {
	case DecisionSummarize:
		res.Summary = strings.TrimSpace(res.Summary)
		if res.Summary == "" {
			return nil, errors.New("decision が summarize なのに summary が空です")
		}
		res.Summary = TruncateRunes(res.Summary, MaxSummaryRunes)
	case DecisionSkip, DecisionNotReady, DecisionError:
		res.Summary = ""
	default:
		return nil, fmt.Errorf("decision が不正です: %q", res.Decision)
	}
	return &res, nil
}

// TruncateRunes は s を max 文字以内に切り詰めます。切り詰めた場合は末尾を「…」にします。
func TruncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

func listIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !ValidID(id) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// writeFileAtomic は一時ファイルに書いてから rename し、書きかけのファイルが残らないようにします。
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}
