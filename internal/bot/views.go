package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type issue struct {
	Repo  json.Number `json:"repo_id,omitempty"`
	Stage string      `json:"stage"`
	Error string      `json:"error"`
}
type report struct {
	At     string  `json:"at"`
	Errors []issue `json:"errors"`
}
type repository struct {
	Name           string          `json:"name"`
	Source         string          `json:"source_status"`
	Git            string          `json:"git_snapshot"`
	Meta           string          `json:"metadata_snapshot"`
	Published      string          `json:"published_at"`
	GitChecked     string          `json:"git_checked_at"`
	MetaChecked    string          `json:"metadata_checked_at"`
	Pending        json.RawMessage `json:"pending"`
	PublishPending bool            `json:"publish_pending"`
	DrivePending   bool            `json:"drive_pending"`
}
type view struct {
	Repos                                   map[string]repository `json:"repositories"`
	Runs                                    map[string]report     `json:"runs"`
	Last                                    report                `json:"last_run"`
	Discovery                               string                `json:"last_discovery"`
	git, meta, published, preserved, queued int
	busy, low, stale, incomplete            bool
	disk                                    core.Disk
	cooldown                                time.Time
	problems                                []issue
	observed                                map[issue]string
	fresh                                   bool
}

func parsed(s string) time.Time { t, _ := time.Parse(time.RFC3339Nano, s); return t }
func (b *bot) stamp(s string) string {
	t := parsed(s)
	if t.IsZero() {
		return "暂无记录"
	}
	return t.In(b.zone).Format("01-02 15:04")
}
func busy(root string) bool {
	f, err := core.Lock(context.Background(), filepath.Join(root, ".controller.lock"), false)
	if err != nil {
		return true
	}
	f.Close()
	return false
}
func read(root, name string, out any) error {
	err := core.ReadJSON(filepath.Join(root, name+".json"), out)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (b *bot) snapshot(now time.Time) (view, int64, error) {
	root := b.c.DataDir
	var v view
	last, events, err := b.db.reports()
	v.fresh = last != 0
	if err != nil {
		return v, 0, err
	}
	if err = read(root, "state", &v); err != nil {
		return v, 0, err
	}
	if v.Runs == nil {
		v.Runs = map[string]report{}
		if len(v.Last.Errors) > 0 {
			v.Runs["legacy"] = v.Last
		}
	}
	for _, k := range []string{"verify", "drill"} {
		var r report
		if err = read(root, k+"-result", &r); err != nil {
			return v, 0, err
		}
		if r.At != "" || len(r.Errors) > 0 {
			v.Runs[k] = r
		}
	}
	// A preflight failure can emit without writing state.json.
	for kind, r := range events {
		keys := []string{kind}
		if kind == "all" {
			keys = []string{"git", "metadata"}
		}
		for _, k := range keys {
			if parsed(r.At).After(parsed(v.Runs[k].At)) {
				v.Runs[k] = r
			}
		}
	}
	for _, k := range []string{"git", "metadata"} {
		if r := v.Runs[k]; parsed(r.At).After(parsed(v.Last.At)) {
			v.Last = r
		}
	}
	if !parsed(v.Runs["sync"].At).After(parsed(v.Last.At)) {
		delete(v.Runs, "sync")
	}
	v.observed = map[issue]string{}
	for _, kind := range slices.Sorted(maps.Keys(v.Runs)) {
		for _, e := range v.Runs[kind].Errors {
			if e.Stage == "" {
				e.Stage = kind
			}
			if _, ok := v.observed[e]; !ok {
				v.problems = append(v.problems, e)
			}
			at := v.Runs[kind].At
			if parsed(at).After(parsed(v.observed[e])) {
				v.observed[e] = at
			}
		}
	}
	var backoff struct{ Until float64 }
	if err = read(root, "destination-backoff", &backoff); err != nil {
		return v, 0, err
	}
	if int64(backoff.Until) > now.Unix() {
		v.cooldown = time.Unix(int64(backoff.Until), 0)
	}
	v.disk, err = core.Usage(root)
	if err != nil {
		return v, 0, err
	}
	v.low = v.disk.Free < b.c.MinimumFreeBytes
	v.busy = busy(root)
	cutoff := now.Add(-time.Hour)
	for id, r := range v.Repos {
		if r.Source == "excluded_preserved" {
			delete(v.Repos, id)
			continue
		}
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			return v, 0, errors.New("invalid repository ID")
		}
		if r.Source == "not_listed_preserved" {
			v.preserved++
		}
		if r.Git != "" {
			v.git++
		}
		if r.Meta != "" {
			v.meta++
		}
		if r.Published != "" && !r.PublishPending {
			v.published++
		}
		if r.DrivePending {
			v.queued++
		}
		if r.Source == "accessible" && (parsed(r.GitChecked).Before(cutoff) || parsed(r.MetaChecked).Before(cutoff)) {
			v.stale = true
		}
		pending := len(r.Pending) > 0 && string(r.Pending) != "null" && string(r.Pending) != "{}"
		missing := r.Source != "accessible" && r.Source != "not_listed_preserved"
		if r.Git == "" || r.Meta == "" || r.DrivePending || r.PublishPending || pending || missing {
			v.incomplete = true
		}
	}
	if parsed(cmp.Or(v.Last.At, v.Discovery)).Before(cutoff) {
		v.stale = true
	}
	return v, last, nil
}

func (b *bot) status(v view) string {
	summary := "运行正常"
	switch {
	case v.low:
		summary = "工作盘空间不足"
	case len(v.problems) > 0:
		summary = fmt.Sprintf("有 %d 项问题", len(v.problems))
	case v.busy:
		summary = "任务进行中"
	case v.Discovery == "":
		summary = "等待首次发现"
	case v.stale:
		summary = "超过一小时未核对"
	case v.incomplete:
		summary = "等待补传或同步"
	}
	text := fmt.Sprintf("<b>GitHub 备份 · %s</b>\n\n仓库 %d 个，另有 %d 个原有仓库受保护\n代码归档 %d · 数据归档 %d · 私密副本 %d\nDrive 待补传 %d · 剩余 %.1f GiB\n最近备份检查 %s", summary, len(v.Repos), len(b.c.ProtectedDestinationIDs), v.git, v.meta, v.published, v.queued, float64(v.disk.Free)/(1<<30), b.stamp(v.Last.At))
	if v.preserved > 0 {
		text += fmt.Sprintf("\n已保留 %d 个源清单缺失仓库的历史", v.preserved)
	}
	if !v.cooldown.IsZero() {
		text += "\n目标写入暂停至 " + b.stamp(v.cooldown.Format(time.RFC3339))
	}
	for _, kind := range []string{"verify", "drill"} {
		if r, ok := v.Runs[kind]; ok {
			result := "通过"
			if len(r.Errors) > 0 {
				result = "失败"
			}
			text += "\n" + labels[kind] + result + " · " + b.stamp(r.At)
		}
	}
	return text + "\n\n/repos 仓库清单　/history 手动任务"
}

func repoPage(v view, show bool, page int) (string, int, int) {
	ids := slices.SortedFunc(maps.Keys(v.Repos), func(a, b string) int { return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b)) })
	pages := max(1, (len(ids)+5)/6)
	page = min(max(page, 0), pages-1)
	text := fmt.Sprintf("<b>仓库进度</b>　%d/%d", page+1, pages)
	if len(ids) == 0 {
		text += "\n等待首次发现。"
	}
	for _, id := range ids[page*6 : min(len(ids), page*6+6)] {
		r := v.Repos[id]
		label := "#" + id
		if show && r.Name != "" {
			name := []rune(r.Name)
			label = html.EscapeString(string(name[:min(48, len(name))]))
		}
		text += "\n\n<b>" + label + "</b>\n"
		for i, ok := range []bool{r.Git != "", r.Meta != "", r.Published != "" && !r.PublishPending} {
			if ok {
				text += "✓ "
			} else {
				text += "… "
			}
			text += []string{"代码　", "数据　", "副本"}[i]
		}
		if r.Source == "not_listed_preserved" {
			text += "\n源清单缺失，已有备份保留"
		}
	}
	return text, page, pages
}

var labels = map[string]string{"backup": "增量备份", "git": "代码同步", "metadata": "数据同步", "verify": "归档校验", "drill": "恢复演练"}

func (b *bot) history() (string, error) {
	list, err := b.db.recent()
	if err != nil {
		return "", err
	}
	text := "<b>手动任务</b>"
	if len(list) == 0 {
		return text + "\n尚无手动任务。", nil
	}
	statuses := map[string]string{"queued": "排队中", "running": "进行中", "done": "完成", "failed": "失败", "interrupted": "中断", "cancelled": "取消"}
	for _, j := range list {
		text += fmt.Sprintf("\n%s　%s　%s\n<code>%s</code>\n", b.stamp(j.created), labels[j.kind], statuses[j.status], html.EscapeString(j.id))
	}
	return text, nil
}

const help = `<b>GitHub 备份</b>
/status 查看进度　/errors 查看问题
/backup 增量备份　/verify 校验归档
/history 手动任务　/repos 仓库清单
/restore 恢复说明　/drill 恢复演练

仅在新问题需要处理时提醒一次。`
const restore = `<b>独立恢复</b>
最新代码可从私密副本克隆。要从 Drive 恢复历史版本，请在 /opt/github-backup 下执行
<pre>docker compose exec scheduler ghbackup snapshots
docker compose exec scheduler ghbackup restore --repo-id ID --target /restore/recovered-ID</pre>
把 ID 换成仓库编号，使用新目录。可用 /drill 进行恢复演练。`
