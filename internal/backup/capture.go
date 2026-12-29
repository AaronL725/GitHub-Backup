package backup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
	"github.com/AaronL725/GitHub-Backup/internal/github"
)

func (b *controller) collectGit(ctx context.Context, rid string, r *repo) error {
	url, err := cloneURL(r.Source)
	if err != nil {
		return err
	}
	dir := b.dir(rid, "git")
	path := filepath.Join(dir, "manifest.json")
	var before manifest
	if err = core.ReadJSON(path, &before); err != nil && !os.IsNotExist(err) {
		return err
	}
	m := manifest{Branch: str(r.Source, "default_branch"), WikiStatus: "disabled", WikiRefs: refs{}}
	m.Refs, err = b.reader.remote(ctx, url)
	if err != nil {
		return err
	}
	wiki := strings.TrimSuffix(url, ".git") + ".wiki.git"
	var warning error
	if r.Source["has_wiki"] == true {
		m.WikiRefs, err = b.reader.remote(ctx, wiki)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			m.WikiRefs = before.WikiRefs
			if m.WikiRefs == nil {
				m.WikiRefs = refs{}
			}
			m.WikiStatus = "attested_empty"
			if len(m.WikiRefs) > 0 || !b.c.AttestUninitializedWikis && !slices.Contains(b.c.EmptyWikiIDs, id(r.Source)) {
				m.WikiStatus = "unavailable_or_uninitialized"
				warning = errors.New("wiki unavailable, check access or attest empty")
			}
		case len(m.WikiRefs) > 0:
			m.WikiStatus = "present"
		default:
			m.WikiStatus = "empty"
		}
	}
	if !r.GitRetry && (r.GitSnapshot != "" || r.GitLocal) && before.Refs != nil && maps.Equal(m.Refs, before.Refs) && maps.Equal(m.WikiRefs, before.WikiRefs) && m.Branch == before.Branch && m.WikiStatus == before.WikiStatus {
		if warning == nil {
			r.GitChecked = core.Now()
		}
		return warning
	}
	size, _ := strconv.ParseInt(fmt.Sprint(r.Source["size"]), 10, 64)
	if err = b.space(max(0, size)*1024, ""); err != nil {
		return err
	}
	if warning != nil && len(m.WikiRefs) > 0 && !exists(filepath.Join(dir, "wiki.git")) {
		if err = b.hydrate(ctx, rid, r, "git"); err != nil {
			return err
		}
	}
	if err = b.begin(rid, r, "git", false); err != nil {
		return err
	}
	if err = b.fetch(ctx, dir, url, &m); err != nil {
		return err
	}
	if len(m.WikiRefs) == 0 {
		if err = os.RemoveAll(filepath.Join(dir, "wiki.git")); err != nil {
			return err
		}
	}
	if err = core.WriteJSON(path, m); err != nil {
		return err
	}
	if err = b.ready(ctx, rid, r); err != nil {
		return err
	}
	if warning == nil {
		r.GitChecked = core.Now()
	}
	return warning
}
func (b *controller) fetch(ctx context.Context, dir, url string, m *manifest) error {
	folder := filepath.Join(dir, "repository.git")
	refs, err := b.reader.fetch(ctx, url, folder, m.Branch)
	if err != nil {
		return err
	}
	m.Refs = refs
	m.LFS, err = b.reader.lfs(ctx, folder, url)
	if err != nil {
		return err
	}
	if len(m.WikiRefs) > 0 && m.WikiStatus == "present" {
		wiki := strings.TrimSuffix(url, ".git") + ".wiki.git"
		folder = filepath.Join(dir, "wiki.git")
		m.WikiRefs, err = b.reader.fetch(ctx, wiki, folder, "master")
		if err != nil {
			return err
		}
		_, err = b.reader.lfs(ctx, folder, wiki)
		if err != nil {
			return err
		}
	}
	return nil
}
func (b *controller) hydrate(ctx context.Context, rid string, r *repo, category string) error {
	if err := b.space(64<<20, rid); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(b.c.DataDir, ".hydrate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	point := r.MetaSnapshot
	if category == "git" {
		point = r.GitSnapshot
	}
	target := filepath.Join(tmp, "data")
	dir := b.dir(rid, category)
	from := filepath.Join(target, "repos", rid, category)
	err = b.unavailable
	if err == nil && category == "metadata" {
		err = b.drive.RestoreMetadata(ctx, rid, target, point, false)
	} else if err == nil {
		_, err = b.drive.Restore(ctx, rid, target, point, category, false)
	}
	if err == nil {
		err = verifyCategory(ctx, b.c, from, category)
	}
	if category == "metadata" {
		if err != nil {
			return fmt.Errorf("hydrate metadata: %w", err)
		}
		return os.Rename(from, dir)
	}
	var expected manifest
	if e := core.ReadJSON(filepath.Join(dir, "manifest.json"), &expected); e != nil {
		return e
	}
	if err == nil {
		var got manifest
		if e := core.ReadJSON(filepath.Join(from, "manifest.json"), &got); e != nil || !reflect.DeepEqual(got, expected) {
			return errors.New("Drive Git point differs from local capture")
		}
	} else {
		b.report.add(rid, "archive_restore", err)
		from = filepath.Join(tmp, "source")
		url, e := cloneURL(r.Source)
		if e != nil {
			return e
		}
		m := expected
		if len(m.WikiRefs) > 0 {
			m.WikiStatus = "present"
		}
		if e = b.fetch(ctx, from, url, &m); e != nil {
			return e
		}
		if e = b.reader.verify(ctx, from, expected); e != nil {
			return fmt.Errorf("source changed after capture: %w", e)
		}
		if e = core.WriteJSON(filepath.Join(from, "manifest.json"), expected); e != nil {
			return e
		}
	}
	for _, name := range []string{"repository.git", "wiki.git"} {
		part := filepath.Join(from, name)
		if !exists(part) {
			continue
		}
		path := filepath.Join(dir, name)
		if err = os.RemoveAll(path); err != nil {
			return err
		}
		if err = os.Rename(part, path); err != nil {
			return err
		}
	}
	return core.SyncDir(dir)
}

// All exporter writes replace a file. The previous tree shares immutable inodes
// with the working tree, including large release assets, until the commit.
func (b *controller) recoverBaseline(rid string) error {
	dir := b.dir(rid, "metadata")
	base := b.dir(rid, ".metadata-baseline")
	journal := b.dir(rid, "metadata-transaction.json")
	if exists(base) {
		var tx struct{ Ready bool }
		if err := core.ReadJSON(journal, &tx); err != nil && !os.IsNotExist(err) {
			return err
		}
		if tx.Ready {
			if err := os.RemoveAll(base); err != nil {
				return err
			}
		} else {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			if err := os.Rename(base, dir); err != nil {
				return err
			}
		}
		if err := core.SyncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	if err := os.Remove(journal); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
func (b *controller) metadata(ctx context.Context, rid string, r *repo, full bool) error {
	full = full || r.MetaForce || age(r.MetaFull) >= 24*time.Hour
	if err := b.space(64<<20, rid); err != nil {
		return err
	}
	dir := b.dir(rid, "metadata")
	base := b.dir(rid, ".metadata-baseline")
	if !exists(dir) && r.MetaSnapshot != "" {
		if err := b.hydrate(ctx, rid, r, "metadata"); err != nil {
			return err
		}
	}
	if err := github.RecoverRename(dir); err != nil {
		return err
	}
	var sink github.ReleaseSink
	if b.unavailable == nil && !r.Queued && b.c.EvictCompletedCache {
		sink = b.drive.ReleaseSink(rid, str(r.Source, "name"))
	}
	if exists(filepath.Join(dir, "checksums.json")) {
		if err := github.VerifyCache(dir); err != nil {
			return err
		}
		if sink != nil && !r.MetaLocal && r.MetaSnapshot != "" {
			if err := github.CompactReleaseCache(ctx, dir, sink); err != nil {
				return fmt.Errorf("compact releases: %w", err)
			}
		}
		temp := base + "-building"
		if err := os.RemoveAll(temp); err != nil {
			return err
		}
		if err := linkTree(dir, temp); err != nil {
			return err
		}
		if err := os.Rename(temp, base); err != nil {
			return err
		}
		if err := core.SyncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	} else if r.MetaSnapshot != "" {
		return errors.New("missing cached metadata checksums")
	}
	if err := b.begin(rid, r, "metadata", full); err != nil {
		return err
	}
	if err := b.source.Export(ctx, r.Source, dir, full, sink); err != nil {
		return fmt.Errorf("export: %w", err)
	}
	if err := core.WriteJSON(filepath.Join(dir, "coverage.json"), object{"collected_at": core.Now(), "full_refresh": full, "mode": "archive; old deleted items retained", "unsupported": Exclusions}); err != nil {
		return err
	}
	sums, err := github.ValidateMetadata(dir)
	if err != nil {
		return err
	}
	for name := range sums {
		switch filepath.Base(name) {
		case "last_update", "reviews_last_update", "coverage.json":
			delete(sums, name)
		}
	}
	data, err := json.Marshal([]any{r.Source, sums})
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	if exists(base) {
		if err = core.WriteJSON(b.dir(rid, "metadata-transaction.json"), object{"ready": true}); err != nil {
			return err
		}
	}
	if (r.MetaLocal || r.MetaSnapshot != "") && r.Hash == hash {
		r.Pending = nil
		r.MetaForce = false
	} else {
		r.Pending.Hash = hash
		if err = b.ready(ctx, rid, r); err != nil {
			return err
		}
	}
	r.MetaChecked = core.Now()
	if full {
		r.MetaFull = r.MetaChecked
	}
	if err = b.save(); err != nil {
		return err
	}
	return b.recoverBaseline(rid)
}
