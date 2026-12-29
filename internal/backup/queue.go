package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/archive"
	"github.com/AaronL725/GitHub-Backup/internal/core"
	"github.com/AaronL725/GitHub-Backup/internal/github"
)

// Git may rewrite refs and config in place. Only immutable object files and
// metadata updated by atomic replacement can be shared with a pending upload.
func linkTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if !info.Mode().IsRegular() {
			return errors.New("non-regular file in capture")
		}
		if filepath.Base(src) != "git" || strings.Contains(rel, "/objects/") {
			return os.Link(path, target)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer out.Close()
		if _, err = io.Copy(out, f); err != nil {
			return err
		}
		return out.Sync()
	})
}

type capture struct {
	At       string `json:"at"`
	ID       string `json:"repo_id"`
	Category string `json:"category"`
	Complete bool   `json:"complete"`
}

func (b *controller) enqueue(rid string, r *repo) error {
	root := filepath.Join(b.c.DataDir, "drive-queue")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	p := r.Pending
	when, err := time.Parse(time.RFC3339Nano, p.Started)
	if err != nil {
		return err
	}
	name := when.UTC().Format("20060102T150405.000000000") + "-" + rid + "-" + p.Category
	temp := filepath.Join(root, ".building-"+name)
	final := filepath.Join(root, name)
	if exists(final) {
		return nil
	}
	if err = os.RemoveAll(temp); err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	dest := filepath.Join(temp, "repos", rid)
	if err = linkTree(b.dir(rid, p.Category), filepath.Join(dest, p.Category)); err != nil {
		return err
	}
	if err = os.Link(b.dir(rid, "source.json"), filepath.Join(dest, "source.json")); err != nil {
		return err
	}
	if err = core.WriteJSON(filepath.Join(temp, "state.json"), b.s); err != nil {
		return err
	}
	if err = core.WriteJSON(filepath.Join(temp, "capture.json"), capture{p.Started, rid, p.Category, p.Ready}); err != nil {
		return err
	}
	if err = os.Rename(temp, final); err != nil {
		return err
	}
	return core.SyncDir(root)
}
func (r *repo) ack(category, point string) {
	if category == "git" {
		r.GitSnapshot = point
		r.GitAt = core.Now()
		r.GitLocal = false
	} else {
		r.MetaSnapshot = point
		r.MetaAt = core.Now()
		r.MetaLocal = false
	}
}
func (r *repo) commit(point string) {
	p := r.Pending
	r.Pending = nil
	if point == "" {
		r.Queued = true
	}
	if !p.Ready {
		return
	}
	if point != "" {
		r.ack(p.Category, point)
	}
	if p.Category == "git" {
		r.GitLocal = point == ""
		r.Publish = true
		r.GitRetry = false
		return
	}
	r.MetaLocal = point == ""
	r.MetaForce = false
	r.Hash = p.Hash
	r.MetaChecked = p.Started
	if p.Full {
		r.MetaFull = p.Started
	}
}
func (b *controller) flush(ctx context.Context, rid string, r *repo) error {
	p := r.Pending
	// Roll back an interrupted refresh before a Git tick can re-upload the entire baseline.
	if p.Category == "metadata" && !p.Ready && b.c.EvictCompletedCache && !r.Queued && !r.MetaLocal && r.MetaSnapshot != "" && exists(b.dir(rid, ".metadata-baseline")) && !exists(b.dir(rid, "metadata-transaction.json")) {
		if err := github.VerifyCache(b.dir(rid, ".metadata-baseline")); err != nil {
			return err
		}
		if err := b.recoverBaseline(rid); err != nil {
			return err
		}
		r.Pending = nil
		r.MetaForce = true
		return b.save()
	}
	if err := os.MkdirAll(b.dir(rid, p.Category), 0700); err != nil {
		return err
	}
	if !exists(b.dir(rid, "source.json")) {
		if err := core.WriteJSON(b.dir(rid, "source.json"), r.Source); err != nil {
			return err
		}
	}
	if p.Ready {
		if err := verifyCategory(ctx, b.c, b.dir(rid, p.Category), p.Category); err != nil {
			return err
		}
	}
	var point string
	err := b.unavailable
	if err == nil && r.Queued {
		err = errors.New("earlier capture pending")
	}
	if err == nil {
		point, err = b.drive.Backup(ctx, rid, p.Category, p.Ready)
		if errors.Is(err, archive.ErrFull) || errors.Is(err, archive.ErrUnavailable) {
			b.unavailable = err
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e := b.enqueue(rid, r); e != nil {
			return errors.Join(err, e)
		}
		point = ""
	}
	r.commit(point)
	return errors.Join(err, b.save())
}
func (b *controller) drain(ctx context.Context) error {
	root := filepath.Join(b.c.DataDir, "drive-queue")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		entries = nil
	} else if err != nil {
		return err
	}
	b.blocked = map[string]bool{}
	blocked := b.blocked
	remaining := map[string]int{}
	type job struct {
		capture
		dir string
	}
	var jobs []job
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".building-") {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		var p capture
		if !entry.IsDir() {
			b.report.add("", "queue", errors.New("unexpected queue entry"))
			continue
		}
		readErr := core.ReadJSON(filepath.Join(dir, "capture.json"), &p)
		_, timeErr := time.Parse(time.RFC3339Nano, p.At)
		if readErr != nil || timeErr != nil || !validID(p.ID) || b.s.Repos[p.ID] == nil || p.Category != "git" && p.Category != "metadata" {
			b.report.add("", "queue", errors.New("invalid queued capture, retained for inspection"))
			children, e := os.ReadDir(filepath.Join(dir, "repos"))
			if e != nil {
				continue
			}
			for _, child := range children {
				blocked[child.Name()] = true
			}
			continue
		}
		remaining[p.ID]++
		jobs = append(jobs, job{p, dir})
	}
	for rid, r := range b.s.Repos {
		if r.Queued && remaining[rid] == 0 && !blocked[rid] {
			blocked[rid] = true
			b.report.add(rid, "queue", errors.New("queue entry missing, preserving local captures"))
		}
		r.Queued = remaining[rid] > 0 || blocked[rid]
	}
	// Legacy and current queue names use different timestamps.
	slices.SortStableFunc(jobs, func(a, b job) int { return compareTime(a.At, b.At) })
	for _, j := range jobs {
		if b.unavailable != nil {
			break
		}
		if blocked[j.ID] {
			continue
		}
		r := b.s.Repos[j.ID]
		if err := verifyTree(ctx, b.c, j.dir, j.ID, j.Category, j.Complete); err != nil {
			blocked[j.ID] = true
			b.report.add(j.ID, "queue", err)
			continue
		}
		c := b.c
		c.DataDir = j.dir
		point, err := archive.New(c).Backup(ctx, j.ID, j.Category, j.Complete)
		if err != nil {
			blocked[j.ID] = true
			b.report.add(j.ID, "queue", err)
			if errors.Is(err, archive.ErrFull) || errors.Is(err, archive.ErrUnavailable) {
				b.unavailable = err
			}
			continue
		}
		if j.Complete {
			r.ack(j.Category, point)
		}
		if p := r.Pending; p != nil && p.Started == j.At && p.Category == j.Category {
			r.commit(point)
		}
		remaining[j.ID]--
		r.Queued = remaining[j.ID] > 0
		if err = b.save(); err != nil {
			return err
		}
		if err = os.RemoveAll(j.dir); err != nil {
			return err
		}
		if err = core.SyncDir(root); err != nil {
			return err
		}
	}
	return nil
}
