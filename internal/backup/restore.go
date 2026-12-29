package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/AaronL725/GitHub-Backup/internal/archive"
	"github.com/AaronL725/GitHub-Backup/internal/bot"
	"github.com/AaronL725/GitHub-Backup/internal/core"
	"github.com/AaronL725/GitHub-Backup/internal/github"
)

func verifyCategory(ctx context.Context, c core.Config, dir, category string) error {
	switch category {
	case "git":
		var m manifest
		if err := core.ReadJSON(filepath.Join(dir, "manifest.json"), &m); err != nil {
			return err
		}
		return (git{c: c}).verify(ctx, dir, m)
	case "metadata":
		return github.VerifyCache(dir)
	default:
		return errors.New("invalid capture category")
	}
}
func verifyTree(ctx context.Context, c core.Config, root, rid, kind string, complete bool) error {
	if !validID(rid) {
		return errors.New("invalid repository ID")
	}
	var source object
	dir := filepath.Join(root, "repos", rid)
	if err := core.ReadJSON(filepath.Join(dir, "source.json"), &source); err != nil {
		return err
	}
	if strconv.FormatInt(id(source), 10) != rid {
		return errors.New("capture identity mismatch")
	}
	if !complete {
		return nil
	}
	for _, category := range []string{"git", "metadata"} {
		if kind != "" && kind != category {
			continue
		}
		if err := verifyCategory(ctx, c, filepath.Join(dir, category), category); err != nil {
			return err
		}
	}
	return nil
}
func Restore(ctx context.Context, c core.Config, rid, target, snapshot, kind string) (string, error) {
	if !validID(rid) || target == "" || kind != "" && kind != "git" && kind != "metadata" {
		return "", errors.New("invalid restore request")
	}
	path, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if exists(path) {
		return "", errors.New("restore target already exists")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	if parent != filepath.Dir(path) || core.Within(c.DataDir, path) || c.LocalStorageLimitBytes > 0 && !core.Within("/restore", path) {
		return "", errors.New("unsafe restore target")
	}
	a := archive.New(c)
	point, err := a.Restore(ctx, rid, path, snapshot, kind, true)
	if err != nil {
		return "", err
	}
	if kind == "" && snapshot != "latest" {
		git := exists(filepath.Join(path, "repos", rid, "git"))
		meta := exists(filepath.Join(path, "repos", rid, "metadata"))
		if git && !meta {
			kind = "git"
		} else if meta && !git {
			kind = "metadata"
		}
	}
	if kind != "git" {
		if err = github.VerifyChecksums(filepath.Join(path, "repos", rid, "metadata")); err != nil {
			return "", err
		}
	}
	if err = verifyTree(ctx, c, path, rid, kind, true); err != nil {
		return "", err
	}
	return point, nil
}
func Verify(ctx context.Context, c core.Config, kind, rid string) (*Report, error) {
	r := &Report{Kind: kind, ID: rid, Errors: []Issue{}}
	r.add(rid, kind, check(ctx, c, r))
	r.At = core.Now()
	if err := core.WriteJSON(filepath.Join(c.DataDir, kind+"-result.json"), r); err != nil {
		return nil, err
	}
	return r, bot.Emit(c.DataDir, kind, r)
}
func check(ctx context.Context, c core.Config, r *Report) error {
	b, err := newController(c)
	if err != nil {
		return err
	}
	cursor := filepath.Join(c.DataDir, "plain-verification.json")
	if r.Kind == "drill" {
		cursor = filepath.Join(c.DataDir, "drill.json")
	}
	ids := []string{}
	for _, rid := range b.s.ids() {
		e := b.s.Repos[rid]
		if e.GitSnapshot != "" && e.MetaSnapshot != "" {
			ids = append(ids, rid)
		}
	}
	if len(ids) == 0 && r.ID == "" {
		rows, e := b.drive.Snapshots(ctx, "")
		if e != nil {
			return e
		}
		types := map[string]map[string]bool{}
		for _, row := range rows {
			rid := str(row, "repo_id")
			if !validID(rid) || row["complete"] != true {
				continue
			}
			if types[rid] == nil {
				types[rid] = map[string]bool{}
			}
			types[rid][str(row, "category")] = true
		}
		for rid, kinds := range types {
			if kinds["git"] && kinds["metadata"] {
				ids = append(ids, rid)
			}
		}
		slices.Sort(ids)
	}
	var prev struct {
		ID    string `json:"repo_id"`
		Index int    `json:"index"`
	}
	if err = core.ReadJSON(cursor, &prev); err != nil && !os.IsNotExist(err) {
		return err
	}
	if r.ID == "" {
		if len(ids) == 0 {
			return errors.New("no complete point for verification")
		}
		r.ID = ids[(slices.Index(ids, prev.ID)+1)%len(ids)]
	}
	if !validID(r.ID) {
		return errors.New("invalid repository ID")
	}
	tmp, err := os.MkdirTemp(c.DataDir, "ghbackup-drill-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, category := range []string{"git", "metadata"} {
		snapshot := "latest"
		if e := b.s.Repos[r.ID]; e != nil {
			snapshot = e.GitSnapshot
			if category == "metadata" {
				snapshot = e.MetaSnapshot
			}
			if snapshot == "" {
				return errors.New("missing completed snapshot")
			}
		}
		target := filepath.Join(tmp, category)
		restore := func() error {
			if category == "metadata" {
				return b.drive.RestoreMetadata(ctx, r.ID, target, snapshot, true)
			}
			_, err := b.drive.Restore(ctx, r.ID, target, snapshot, category, false)
			return err
		}
		if err = restore(); errors.Is(err, core.ErrSpace) && c.EvictCompletedCache {
			disk, e := core.Usage(c.DataDir)
			if e != nil {
				return e
			}
			if e = b.space(disk.Total*3/4, ""); e != nil {
				return e
			}
			err = restore()
		}
		if err != nil {
			return fmt.Errorf("restore %s: %w", category, err)
		}
		if err = verifyTree(ctx, c, target, r.ID, category, true); err != nil {
			return err
		}
		if err = os.RemoveAll(target); err != nil {
			return err
		}
	}
	return core.WriteJSON(cursor, object{"index": slices.Index(ids, r.ID), "repo_id": r.ID, "at": core.Now()})
}
