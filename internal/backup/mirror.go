package backup

import (
	"context"
	"errors"
	"fmt"
	"github.com/AaronL725/GitHub-Backup/internal/core"
	"github.com/AaronL725/GitHub-Backup/internal/github"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

func ownerID(obj object) int64 { owner, _ := obj["owner"].(object); return id(owner) }
func account(ctx context.Context, api *github.Client, owner string, known int64) (int64, error) {
	u, err := api.Get(ctx, "/user")
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(str(u, "login"), owner) || u["type"] != "User" || id(u) < 1 || known != 0 && known != id(u) {
		return 0, errors.New("account identity mismatch")
	}
	return id(u), nil
}
func inventory(ctx context.Context, api *github.Client, oid int64) ([]object, error) {
	all, err := api.Pages(ctx, "/user/repos?affiliation=owner&sort=full_name")
	if err != nil {
		return nil, err
	}
	repos := []object{}
	seen := map[int64]bool{}
	for _, row := range all {
		if ownerID(row) != oid {
			continue
		}
		if _, err := cloneURL(row); err != nil {
			return nil, err
		}
		if id(row) <= 0 || seen[id(row)] {
			return nil, errors.New("inconsistent repository list")
		}
		seen[id(row)] = true
		repos = append(repos, row)
	}
	return repos, nil
}
func Inventory(ctx context.Context, c core.Config) (object, error) {
	api := github.New(c, false)
	oid, err := account(ctx, api, c.SourceOwner, 0)
	if err != nil {
		return nil, err
	}
	rows, err := inventory(ctx, api, oid)
	if err != nil {
		return nil, err
	}
	for i, v := range rows {
		row := object{}
		for _, key := range strings.Fields("id full_name private fork archived size has_wiki has_issues has_discussions") {
			row[key] = v[key]
		}
		rows[i] = row
	}
	return object{"owner_id": oid, "repositories": rows, "coverage_exclusions": Exclusions}, nil
}
func (b *controller) discover(ctx context.Context) error {
	oid, err := account(ctx, b.source, b.c.SourceOwner, b.s.SourceID)
	if err != nil {
		return err
	}
	if oid == b.s.DestinationID {
		return errors.New("source and destination IDs match")
	}
	rows, err := inventory(ctx, b.source, oid)
	if err != nil {
		return err
	}
	b.s.SourceID = oid
	for _, r := range b.s.Repos {
		if r.MissingSince == "" {
			r.MissingSince = core.Now()
		}
		r.Status = "not_listed_preserved"
	}
	for _, source := range rows {
		rid := strconv.FormatInt(id(source), 10)
		r := b.s.Repos[rid]
		if len(b.c.IncludeRepoIDs) > 0 && !slices.Contains(b.c.IncludeRepoIDs, id(source)) {
			if r != nil {
				r.Status = "excluded_preserved"
			}
			continue
		}
		if r == nil {
			r = &repo{Aliases: []string{}}
			b.s.Repos[rid] = r
		}
		name := str(source, "name")
		if r.Name != "" && name != r.Name && !slices.Contains(r.Aliases, r.Name) {
			r.Aliases = append(r.Aliases, r.Name)
		}
		r.Source = source
		r.Name = name
		r.FullName = str(source, "full_name")
		r.MissingSince = ""
		r.Status = "accessible"
	}
	b.s.Discovery = core.Now()
	return b.save()
}
func backupName(name, rid string) string {
	suffix := "--" + rid
	return name[:min(len(name), 100-len(suffix))] + suffix
}
func (b *controller) targetPath(name string) string {
	return "/repos/" + b.c.DestinationOwner + "/" + name
}
func (b *controller) checkTarget(ctx context.Context, r *repo, disable bool) (object, error) {
	if r.TargetID <= 0 || slices.Contains(b.c.ProtectedDestinationIDs, r.TargetID) {
		return nil, errors.New("protected or missing destination ID")
	}
	if !validFullName.MatchString(b.c.DestinationOwner+"/"+r.Target) || r.Target == ".." || r.Target == "." {
		return nil, errors.New("invalid destination name")
	}
	target, err := b.dest.Get(ctx, b.targetPath(r.Target))
	if err != nil {
		return nil, err
	}
	if id(target) != r.TargetID || ownerID(target) != b.s.DestinationID || target["fork"] != false {
		return nil, errors.New("destination repository identity mismatch")
	}
	if _, err = cloneURL(target); err != nil {
		return nil, err
	}
	path := b.targetPath(str(target, "name"))
	if target["private"] != true {
		_, err = b.dest.Call(ctx, "PATCH", path, object{"private": true})
		return nil, errors.Join(errors.New("destination was public, upload stopped for privacy repair"), err)
	}
	if target["archived"] == true {
		return nil, errors.New("destination archived")
	}
	if disable {
		if _, err = b.dest.Call(ctx, "PUT", path+"/actions/permissions", object{"enabled": false}); err != nil {
			return nil, err
		}
	}
	return target, nil
}
func (b *controller) ensureTarget(ctx context.Context, rid string, r *repo) (object, error) {
	wanted := backupName(r.Name, rid)
	created := r.TargetID == 0
	if created {
		marker := fmt.Sprintf("ghbackup source-id=%s owner-id=%d", rid, b.s.SourceID)
		t, err := b.dest.Get(ctx, b.targetPath(wanted))
		switch {
		case errors.Is(err, github.ErrNotFound):
			t, err = b.dest.Call(ctx, "POST", "/user/repos", object{"name": wanted, "private": true, "description": marker, "has_issues": false, "has_wiki": false, "has_projects": false})
			if err != nil {
				return nil, err
			}
		case err != nil:
			return nil, err
		case t["description"] != marker:
			return nil, errors.New("destination name collision")
		}
		if id(t) < 1 || ownerID(t) != b.s.DestinationID || slices.Contains(b.c.ProtectedDestinationIDs, id(t)) {
			return nil, errors.New("refusing unrelated destination")
		}
		r.TargetID = id(t)
		r.Target = str(t, "name")
		r.Publish = true
		if err = b.save(); err != nil {
			return nil, err
		}
	}
	t, err := b.checkTarget(ctx, r, created)
	if err != nil {
		return nil, err
	}
	if name := str(t, "name"); name != r.Target {
		r.Target = name
		if err = b.save(); err != nil {
			return nil, err
		}
	}
	if r.Target == wanted {
		return t, nil
	}
	other, err := b.dest.Get(ctx, b.targetPath(wanted))
	if err != nil && !errors.Is(err, github.ErrNotFound) {
		return nil, err
	}
	if other != nil && id(other) != r.TargetID {
		return nil, errors.New("rename collision")
	}
	t, err = b.dest.Call(ctx, "PATCH", b.targetPath(r.Target), object{"name": wanted})
	if err != nil {
		return nil, err
	}
	if id(t) != r.TargetID || str(t, "name") != wanted {
		return nil, errors.New("destination changed during rename")
	}
	r.Target = wanted
	if err = b.save(); err != nil {
		return nil, err
	}
	return b.checkTarget(ctx, r, false)
}
func (b *controller) mirror(ctx context.Context, rid string, r *repo, t object) error {
	if r.Pending != nil || r.GitRetry || r.GitSnapshot == "" && !r.GitLocal {
		return nil
	}
	url, err := cloneURL(t)
	if err != nil {
		return err
	}
	var m manifest
	dir := b.dir(rid, "git")
	if err = core.ReadJSON(filepath.Join(dir, "manifest.json"), &m); err != nil {
		return err
	}
	if m.Refs == nil {
		return errors.New("missing captured refs")
	}
	expected := visible(m.Refs)
	actual, err := b.writer.remote(ctx, url)
	if err != nil {
		return err
	}
	if !maps.Equal(visible(actual), expected) || t["default_branch"] != m.Branch && expected["refs/heads/"+m.Branch] != "" {
		r.Publish = true
	}
	if !r.Publish {
		return nil
	}
	if age(r.Retry) < 0 {
		return errors.New("mirror retry deferred")
	}
	if err = b.save(); err != nil {
		return err
	}
	if maps.Equal(visible(actual), expected) && t["default_branch"] == m.Branch && len(m.LFS) == 0 {
		_, err = b.checkTarget(ctx, r, false)
	} else {
		err = b.publish(ctx, rid, r, url, m, expected)
	}
	if err != nil {
		r.Failures++
		r.Retry = time.Now().UTC().Add(min(24*time.Hour, 15*time.Minute<<min(r.Failures-1, 7))).Format(time.RFC3339Nano)
		return err
	}
	r.Publish = false
	r.Published = core.Now()
	r.Retry = ""
	r.Failures = 0
	return b.save()
}
func (b *controller) publish(ctx context.Context, rid string, r *repo, url string, m manifest, expected refs) error {
	dir := b.dir(rid, "git")
	folder := filepath.Join(dir, "repository.git")
	if !exists(folder) {
		if err := b.hydrate(ctx, rid, r, "git"); err != nil {
			return err
		}
	}
	if err := b.reader.verify(ctx, dir, m); err != nil {
		return err
	}
	target, err := b.checkTarget(ctx, r, true)
	if err != nil {
		return err
	}
	if current, _ := cloneURL(target); current != url {
		return errors.New("destination URL changed")
	}
	if len(m.LFS) > 0 {
		if err = b.writer.do(ctx, "-C", folder, "-c", "lfs.url="+url+"/info/lfs", "lfs", "push", "--all", url); err != nil {
			return err
		}
	}
	path := b.targetPath(r.Target)
	if m.Branch != "" && expected["refs/heads/"+m.Branch] != "" {
		if err = b.writer.pushDefault(ctx, folder, url, m.Branch); err != nil {
			return err
		}
		if target["default_branch"] != m.Branch {
			if _, err = b.dest.Call(ctx, "PATCH", path, object{"default_branch": m.Branch}); err != nil {
				return err
			}
		}
	}
	if err = b.writer.do(ctx, "-C", folder, "push", "--atomic", "--prune", url, specs[0], specs[1]); err != nil {
		return err
	}
	actual, err := b.writer.remote(ctx, url)
	if err != nil {
		return err
	}
	if !maps.Equal(visible(actual), expected) {
		return errors.New("destination refs differ after push")
	}
	_, err = b.checkTarget(ctx, r, false)
	return err
}
