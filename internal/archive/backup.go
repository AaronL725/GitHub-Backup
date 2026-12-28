package archive

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type fileInfo struct {
	SHA      string `json:"sha256"`
	MD5      string `json:"md5"`
	Size     int64  `json:"size"`
	Original string `json:"original"`
}
type manifest struct {
	point
	Prefix string              `json:"current_prefix"`
	Files  map[string]fileInfo `json:"files"`
	Dirs   []string            `json:"directories"`
	Code   *bool               `json:"code_exported,omitempty"`
}

func (m *manifest) add(ctx context.Context, path, key, original string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sha, md := sha256.New(), md5.New()
	size, err := io.Copy(io.MultiWriter(sha, md), f)
	if err != nil {
		return err
	}
	m.Files[key] = fileInfo{hex.EncodeToString(sha.Sum(nil)), hex.EncodeToString(md.Sum(nil)), size, original}
	return nil
}

func (m *manifest) stage(ctx context.Context, source, stage, name string) error {
	dir := filepath.Join(source, m.Category)
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			if !entry.IsDir() {
				return errors.New("invalid capture directory")
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if !safePath(rel) {
			return errInvalid
		}
		key := "Git历史/" + rel
		if m.Category == "git" {
			_, rest, _ := strings.Cut(rel, "/")
			if entry.Name() == "hooks" || entry.Name() == "FETCH_HEAD" || rest == "lfs/logs" || rest == "lfs/tmp" || rest == "lfs/incomplete" {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				m.Dirs = append(m.Dirs, "git/"+rel)
				return os.MkdirAll(filepath.Join(stage, key), 0700)
			}
			if strings.HasSuffix(rel, ".lock") {
				return nil
			}
		} else {
			if entry.IsDir() {
				return nil
			}
			if suffix, ok := strings.CutPrefix(rel, "export/repositories/"+name+"/"); ok {
				key = "元数据/" + suffix
			} else if strings.HasPrefix(rel, "releases/") {
				key = "元数据/" + rel
			} else {
				key = "元数据/_校验资料/" + rel
			}
		}
		if !entry.Type().IsRegular() {
			return errors.New("unexpected non-regular file in capture")
		}
		dest := filepath.Join(stage, key)
		if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		if err = os.Link(path, dest); err != nil {
			return err
		}
		return m.add(ctx, dest, key, m.Category+"/"+rel)
	})
}

func validFolder(folder, rid string) bool {
	return !strings.Contains(folder, "/") && safePath(folder) && strings.HasSuffix(folder, "--"+rid)
}

func (a *Archive) folder(ctx context.Context, tmp, rid, name string) (string, error) {
	var catalog map[string]string
	if err := a.read(ctx, system+"repos.json", &catalog); err != nil {
		return "", err
	}
	if catalog == nil {
		return "", errInvalid
	}
	old := catalog[rid]
	if old != "" && !validFolder(old, rid) {
		return "", errInvalid
	}
	if name == "" {
		if old == "" {
			return "", errInvalid
		}
		return old, nil
	}
	wanted := name + "--" + rid
	if old == wanted {
		return old, nil
	}
	if old != "" {
		err := a.run(ctx, nil, "lsjson", a.remote+old, "--stat")
		if err == nil {
			if err = a.run(ctx, nil, "moveto", a.remote+old, a.remote+wanted); err != nil {
				return "", err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	catalog[rid] = wanted
	if err := a.put(ctx, tmp, system+"repos.json", catalog); err != nil {
		return "", err
	}
	return wanted, nil
}

func (a *Archive) Backup(ctx context.Context, rid, category string, complete bool) (string, error) {
	if !validRepo.MatchString(rid) || !validKind(category) {
		return "", errInvalid
	}
	if err := core.EnsureSpace(a.c, 64<<20, false); err != nil {
		return "", err
	}
	source := filepath.Join(a.c.DataDir, "repos", rid)
	var repo struct {
		ID     json.Number
		Name   string
		Branch string `json:"default_branch"`
	}
	if err := core.ReadJSON(filepath.Join(source, "source.json"), &repo); err != nil {
		return "", err
	}
	if repo.ID.String() != rid || !safePath(repo.Name) || strings.Contains(repo.Name, "/") {
		return "", errInvalid
	}
	var capture struct{ At string }
	if err := core.ReadJSON(filepath.Join(a.c.DataDir, "capture.json"), &capture); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if capture.At == "" {
		capture.At = core.Now()
	}
	now, err := time.Parse(time.RFC3339Nano, capture.At)
	if err != nil {
		return "", err
	}
	var raw [16]byte
	rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	stamp := now.Local().Format("2006-01-02/150405") + "-" + category + "-" + id[:8]
	m := manifest{point: point{id, rid, category, complete, capture.At, "恢复点/" + stamp}, Files: map[string]fileInfo{}, Dirs: []string{}}
	if !complete {
		m.Prefix = "未完成采集/" + category + "/"
	}
	tmp, err := os.MkdirTemp(a.c.DataDir, ".plain-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	stage := filepath.Join(tmp, "files")
	if err = m.stage(ctx, source, stage, repo.Name); err != nil {
		return "", err
	}
	prefixes := []string{"元数据"}
	if category == "git" {
		prefixes = []string{"Git历史"}
		m.Code = new(bool)
		if complete {
			if err = m.export(ctx, a.c, filepath.Join(source, "git/repository.git"), repo.Branch, filepath.Join(stage, "代码")); err != nil {
				return "", err
			}
			prefixes = append(prefixes, "代码")
		}
	}
	folder, err := a.folder(ctx, tmp, rid, repo.Name)
	if err != nil {
		return "", err
	}
	for _, prefix := range prefixes {
		dir := filepath.Join(stage, prefix)
		if err = os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
		current := a.remote + folder + "/" + m.Prefix + prefix
		history := a.remote + folder + "/历史/" + stamp + "/" + m.Prefix + prefix
		op := "sync"
		// Release binaries already verified on Drive are absent from the local cache.
		if category == "metadata" && complete {
			op = "copy"
		}
		if err = a.run(ctx, nil, op, dir, current, "--checksum", "--no-update-modtime", "--backup-dir", history, "--create-empty-src-dirs"); err != nil {
			return "", err
		}
		if err = a.run(ctx, nil, "check", dir, current, "--one-way", "--checksum"); err != nil {
			return "", err
		}
	}
	if category == "metadata" && complete {
		if err = a.addRemoteReleases(ctx, source, a.remote+folder+"/元数据", &m); err != nil {
			return "", err
		}
	}
	control := filepath.Join(tmp, "control")
	if err = core.WriteJSON(filepath.Join(control, "manifest.json"), m); err != nil {
		return "", err
	}
	for _, file := range []string{filepath.Join(source, "source.json"), filepath.Join(a.c.DataDir, "state.json")} {
		if err = os.Link(file, filepath.Join(control, filepath.Base(file))); err != nil {
			return "", err
		}
	}
	if err = a.run(ctx, nil, "copy", control, a.remote+folder+"/"+m.Control, "--checksum"); err != nil {
		return "", err
	}
	recovery := filepath.Join(a.c.DataDir, "recovery")
	if _, err = os.Stat(recovery); err == nil {
		if err = a.run(ctx, nil, "copy", recovery, a.remote+system+"recovery", "--checksum", "--no-update-modtime"); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Publishing the index is the commit point, after all files have passed checks.
	if err = a.put(ctx, tmp, fmt.Sprintf("%sindex/%s/%s.json", system, rid, id), m.point); err != nil {
		return "", err
	}
	return id, nil
}
