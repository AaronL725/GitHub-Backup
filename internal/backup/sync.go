package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/archive"
	"github.com/AaronL725/GitHub-Backup/internal/bot"
	"github.com/AaronL725/GitHub-Backup/internal/core"
	"github.com/AaronL725/GitHub-Backup/internal/github"
)

var Exclusions = []string{"actions_secrets", "actions_logs_artifacts", "packages", "external_dependencies", "access_settings"}

type controller struct {
	c              core.Config
	s              *State
	source, dest   *github.Client
	reader, writer git
	drive          *archive.Archive
	unavailable    error
	report         *Report
	blocked        map[string]bool
}

func newController(c core.Config) (*controller, error) {
	s, err := ReadState(c.DataDir)
	if err != nil {
		return nil, err
	}
	dst := github.New(c, true)
	return &controller{c: c, s: s, source: github.New(c, false), dest: dst, reader: git{c: c, token: c.SourceToken}, writer: git{c: c, token: c.DestinationToken, guard: dst.CheckWrite}, drive: archive.New(c)}, nil
}
func (b *controller) dir(rid, category string) string {
	return filepath.Join(b.c.DataDir, "repos", rid, category)
}
func (b *controller) save() error {
	return core.WriteJSON(filepath.Join(b.c.DataDir, "state.json"), b.s)
}
func (b *controller) record() error {
	r := b.report
	r.At = core.Now()
	b.s.Last = r
	for _, kind := range []string{"git", "metadata"} {
		if r.Kind == kind || r.Kind == "all" {
			b.s.Runs[kind] = r
		}
	}
	if err := b.save(); err != nil {
		return err
	}
	return bot.Emit(b.c.DataDir, r.Kind, r)
}
func Sync(ctx context.Context, c core.Config, kind string, full bool) (*Report, error) {
	if kind != "all" && kind != "git" && kind != "metadata" {
		return nil, errors.New("unknown backup category")
	}
	b, err := newController(c)
	if err != nil {
		return nil, err
	}
	b.report = &Report{Kind: kind, Errors: []Issue{}}
	if err = b.sync(ctx, full); err != nil {
		b.report.add("", "sync", err)
	}
	return b.report, b.record()
}
func (b *controller) sync(ctx context.Context, full bool) error {
	if b.c.SourceToken == "" {
		return errors.New("source token missing")
	}
	b.unavailable = b.drive.Available(ctx)
	if b.unavailable == nil {
		b.unavailable = b.drive.CheckCapacity(ctx)
	}
	if b.unavailable != nil {
		b.report.add("", "archive", b.unavailable)
	}
	if err := b.drain(ctx); err != nil {
		return err
	}
	// A failed listing must leave the previous inventory intact.
	if err := b.discover(ctx); err != nil {
		return fmt.Errorf("discovery: %w", err)
	}
	destination := false
	if b.report.Kind != "metadata" {
		oid, err := account(ctx, b.dest, b.c.DestinationOwner, b.s.DestinationID)
		if err == nil && oid == b.s.SourceID {
			err = errors.New("identical GitHub accounts")
		}
		if err == nil {
			b.s.DestinationID = oid
			destination = true
		} else {
			b.report.add("", "destination", err)
		}
	}
	ids := b.s.ids()
	// Oldest first, so a long export cannot starve the same repositories on every restart.
	if b.report.Kind != "git" {
		slices.SortStableFunc(ids, func(a, c string) int { return compareTime(b.s.Repos[a].MetaChecked, b.s.Repos[c].MetaChecked) })
	}
	for _, rid := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if b.blocked[rid] {
			continue
		}
		r := b.s.Repos[rid]
		if r.Pending != nil {
			err := b.flush(ctx, rid, r)
			b.report.add(rid, "resume", err)
			if r.Pending != nil {
				continue
			}
		}
		if err := b.recoverBaseline(rid); err != nil {
			b.report.add(rid, "rollback", err)
			continue
		}
		if r.Status != "accessible" {
			if destination && r.TargetID != 0 {
				_, err := b.checkTarget(ctx, r, false)
				b.report.add(rid, "audit", err)
			}
			continue
		}
		if b.report.Kind != "metadata" {
			if err := b.collectGit(ctx, rid, r); err != nil {
				b.report.add(rid, "git", err)
			}
			if destination && r.Pending == nil {
				target, err := b.ensureTarget(ctx, rid, r)
				if err == nil {
					err = b.mirror(ctx, rid, r, target)
				}
				b.report.add(rid, "publish", err)
			}
		}
		if b.report.Kind != "git" && r.Pending == nil {
			if err := b.metadata(ctx, rid, r, full); err != nil {
				b.report.add(rid, "metadata", err)
			}
		}
		if b.c.EvictCompletedCache && r.Pending == nil && !r.Queued && !r.Publish && !r.GitRetry && r.GitSnapshot != "" {
			for _, name := range []string{"repository.git", "wiki.git", "code"} {
				b.report.add(rid, "evict", os.RemoveAll(filepath.Join(b.dir(rid, "git"), name)))
			}
		}
	}
	return nil
}
func compareTime(a, b string) int {
	left, _ := time.Parse(time.RFC3339Nano, a)
	right, _ := time.Parse(time.RFC3339Nano, b)
	return left.Compare(right)
}
func (b *controller) space(additional int64, keep string) error {
	err := core.EnsureSpace(b.c, additional, true)
	if !errors.Is(err, core.ErrSpace) || !b.c.EvictCompletedCache {
		return err
	}
	ids := b.s.ids()
	slices.SortStableFunc(ids, func(a, c string) int { return compareTime(b.s.Repos[a].MetaChecked, b.s.Repos[c].MetaChecked) })
	for _, rid := range ids {
		r := b.s.Repos[rid]
		dir := b.dir(rid, "metadata")
		if rid == keep || r.Pending != nil || r.Queued || r.MetaLocal || r.MetaSnapshot == "" || exists(b.dir(rid, ".metadata-baseline")) || !exists(filepath.Join(dir, "checksums.json")) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err = core.EnsureSpace(b.c, additional, true); !errors.Is(err, core.ErrSpace) {
			return err
		}
	}
	return err
}
func (b *controller) begin(rid string, r *repo, category string, full bool) error {
	if r.Pending != nil {
		return errors.New("previous capture not committed")
	}
	if err := os.MkdirAll(b.dir(rid, category), 0700); err != nil {
		return err
	}
	if err := core.WriteJSON(b.dir(rid, "source.json"), r.Source); err != nil {
		return err
	}
	r.Pending = &intent{Category: category, Started: core.Now(), Full: full}
	if category == "metadata" {
		r.MetaForce = true
	} else {
		r.GitRetry = true
	}
	return b.save()
}
func (b *controller) ready(ctx context.Context, rid string, r *repo) error {
	r.Pending.Ready = true
	if err := b.save(); err != nil {
		return err
	}
	return b.flush(ctx, rid, r)
}
