package bot

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type incident struct {
	Since int64
	First string
	Sent  bool
}

// Only allow fixed messages through: upstream errors can include URLs and credentials.
func advice(e issue) string {
	reason := strings.ToLower(e.Error)
	switch {
	case safety(reason):
		return "请立即检查账号身份、目标仓库权限和归档完整性。"
	case strings.Contains(reason, "storage quota exceeded"), strings.Contains(reason, "drive full"):
		return "Drive 容量不足，请释放空间。"
	case strings.Contains(reason, "wiki"):
		return "请检查 Wiki 权限及初始化状态。"
	case strings.Contains(reason, "cooldown"), strings.Contains(reason, "rate limit"):
		return "目标写入限流，等待自动重试。"
	}
	switch e.Stage {
	case "privacy":
		return "请立即检查目标仓库的私密设置。"
	case "target", "publish", "audit", "destination":
		return "请检查目标仓库、权限和保护设置。"
	case "discovery", "sync":
		return "请检查源账号及仓库读取权限。"
	case "verify":
		return "归档校验失败，请检查 Drive 文件并重新校验。"
	case "drill":
		return "恢复演练失败，请检查归档和恢复空间。"
	case "archive", "archive_restore", "queue":
		return "请检查 Drive 授权、容量和上传队列。"
	case "git":
		return "请检查代码仓库及 LFS 读取权限。"
	case "metadata":
		return "请检查相关数据的读取权限。"
	case "space":
		return "备份工作盘空间不足，请检查待补传数据并释放空间。"
	case "progress":
		return "备份进度长时间未更新，请检查调度服务和网络。"
	default:
		return "备份任务异常，请检查 VPS 上的任务记录。"
	}
}
func problems(list []issue, alert bool) string {
	title := "<b>当前问题</b>"
	if alert {
		title = "<b>备份需要处理</b>"
	}
	if len(list) == 0 {
		return title + "\n暂无已报告的问题。"
	}
	groups := map[string][]string{}
	for _, e := range list {
		msg := advice(e)
		groups[msg] = append(groups[msg], string(e.Repo))
	}
	for _, msg := range slices.Sorted(maps.Keys(groups)) {
		ids := groups[msg]
		title += "\n\n" + msg
		if len(ids) > 1 {
			title += fmt.Sprintf("（%d 项）", len(ids))
		}
		if !alert {
			ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" || len(id) > 20 })
			if len(ids) > 0 {
				title += "\n编号 " + strings.Join(ids[:min(5, len(ids))], "、")
			}
		}
	}
	return title
}

func spaceFailure(problem issue) bool {
	return strings.Contains(problem.Error, core.ErrSpace.Error()) || strings.Contains(problem.Error, "no space left on device")
}

func (v view) issues() []issue {
	list := make([]issue, 0, len(v.problems))
	space := v.low
	for _, problem := range v.problems {
		if spaceFailure(problem) {
			space = true
			continue
		}
		list = append(list, problem)
	}
	if space {
		list = append(list, issue{Stage: "space"})
	}
	if v.stale {
		list = append(list, issue{Stage: "progress"})
	}
	return list
}

func safety(reason string) bool {
	for _, word := range []string{
		"privacy", "was public", "identity mismatch", "protected or missing", "source and destination ids match",
		"unsafe", "checksum mismatch", "refusing unrelated", "repository protected", "destination url changed",
	} {
		if strings.Contains(reason, word) {
			return true
		}
	}
	return false
}
func transient(reason string) bool {
	reason = strings.ToLower(reason)
	for _, word := range []string{
		"network", "connection", "timeout", "timed out", "dns", "temporary", "temporarily", "tls handshake",
		"eof", "rate limit", "cooldown", "unavailable", "context deadline", "http 429", "http 50",
		"502 bad gateway", "mirror retry deferred", "no such host", "request canceled",
	} {
		if strings.Contains(reason, word) {
			return true
		}
	}
	return false
}

// Confirm ordinary errors with another failed run, not another poll of the same report.
func (v view) changes(old map[string]incident, now time.Time) (map[string]incident, []issue) {
	next := make(map[string]incident)
	var notify []issue
	for _, e := range v.issues() {
		key := e.Stage + ":" + string(e.Repo)
		unsafe := e.Stage == "privacy" || safety(strings.ToLower(e.Error))
		if unsafe {
			key = "safety:" + key
		}
		if _, ok := next[key]; ok {
			continue
		}
		prev, exists := old[key]
		stamp := v.observed[e]
		if e.Stage == "space" {
			for problem, observed := range v.observed {
				if spaceFailure(problem) && parsed(observed).After(parsed(stamp)) {
					stamp = observed
				}
			}
		} else if stamp == "" {
			stamp = v.Last.At
		}
		if !exists {
			prev = incident{Since: now.Unix(), First: stamp, Sent: old == nil && !(e.Stage == "progress" && v.Discovery == "")}
		}
		elapsed := now.Sub(time.Unix(prev.Since, 0))
		confirmed := elapsed >= 10*time.Minute && stamp != prev.First
		switch {
		case e.Stage == "space":
			repeated := prev.First != "" && parsed(stamp).After(parsed(prev.First))
			confirmed = v.low && v.disk.Free < 64<<20 || elapsed >= 10*time.Minute && (v.low || repeated)
		case e.Stage == "progress":
			confirmed = elapsed >= time.Hour && (!v.busy || elapsed >= 6*time.Hour) && !v.low
		case !unsafe && transient(e.Error):
			confirmed = elapsed >= 30*time.Minute && stamp != prev.First
		case unsafe, e.Stage == "verify", e.Stage == "drill", strings.Contains(e.Error, "storage quota exceeded"):
			confirmed = true
		}
		if confirmed && !prev.Sent {
			notify = append(notify, e)
			prev.Sent = true
		}
		next[key] = prev
	}
	return next, notify
}
func (b *bot) monitor(ctx context.Context, now time.Time) error {
	v, sequence, err := b.snapshot(now)
	if err != nil {
		return err
	}
	var old map[string]incident
	if b.unsaved != nil {
		old = b.unsaved
	} else if err = b.db.get("quiet_incidents", &old); err != nil {
		return err
	}
	next, list := v.changes(old, now)
	if !v.fresh && b.unsaved == nil && old != nil && maps.Equal(old, next) {
		return nil
	}
	if len(list) > 0 {
		if err = b.reply(ctx, "alert", 0, problems(list, true), keyboard(0, 0)); err != nil {
			return err
		}
	}
	// Remember delivery in memory if a full work disk prevents committing it.
	b.unsaved = next
	if err = b.db.save(sequence, map[string]any{"quiet_incidents": next}); err == nil {
		b.unsaved = nil
	}
	return err
}
