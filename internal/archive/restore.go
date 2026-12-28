package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

func (a *Archive) Restore(ctx context.Context, rid, target, snapshot, category string, includeCode bool) (string, error) {
	return a.restore(ctx, rid, target, snapshot, category, includeCode, materialize)
}

type releaseMode int

const (
	materialize releaseMode = iota
	cacheOnly
	readBack
)

// RestoreMetadata builds the controller's cache. Verification streams every release from Drive.
func (a *Archive) RestoreMetadata(ctx context.Context, rid, target, snapshot string, check bool) error {
	mode := cacheOnly
	if check {
		mode = readBack
	}
	_, err := a.restore(ctx, rid, target, snapshot, "metadata", false, mode)
	return err
}

func (a *Archive) restore(ctx context.Context, rid, target, snapshot, category string, includeCode bool, mode releaseMode) (string, error) {
	if _, err := os.Lstat(target); err == nil {
		return "", errors.New("restore target already exists")
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if snapshot == "" {
		snapshot = "latest"
	}
	points, err := a.selectPoints(ctx, rid, snapshot, category)
	if err != nil {
		return "", err
	}
	folder, err := a.folder(ctx, "", rid, "")
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return "", err
	}
	if err = os.Mkdir(target, 0700); err != nil {
		return "", err
	}
	ids := make([]string, 0, len(points))
	for _, p := range points {
		if err = a.restorePoint(ctx, folder, target, p, includeCode, mode); err != nil {
			os.RemoveAll(target)
			return "", err
		}
		ids = append(ids, p.ID)
	}
	return strings.Join(ids, ","), nil
}

func (m *manifest) validate(includeCode bool) (int64, error) {
	if m.Files == nil || m.Prefix != "" {
		return 0, errInvalid
	}
	var size int64
	originals := make(map[string]bool, len(m.Files))
	for _, dir := range m.Dirs {
		if !safePath(dir) || !strings.HasPrefix(dir, m.Category+"/") {
			return 0, errInvalid
		}
	}
	for key, f := range m.Files {
		prefix, _, ok := strings.Cut(key, "/")
		if !ok || !safePath(key) || !safePath(f.Original) || !strings.HasPrefix(f.Original, m.Category+"/") || originals[f.Original] {
			return 0, errInvalid
		}
		if m.Category == "git" && (prefix != "Git历史" && prefix != "代码") || m.Category == "metadata" && prefix != "元数据" {
			return 0, errInvalid
		}
		originals[f.Original] = true
		if prefix == "代码" && !includeCode {
			delete(m.Files, key)
			continue
		}
		if f.Size < 0 || f.Size > math.MaxInt64-size || len(f.SHA) != 64 || len(f.MD5) != 32 {
			return 0, errInvalid
		}
		size += f.Size
	}
	return size, nil
}

type version struct {
	Path   string
	Hashes struct{ MD5 string }
}

func (a *Archive) restorePoint(ctx context.Context, folder, target string, p point, includeCode bool, mode releaseMode) error {
	tmp, err := os.MkdirTemp(target, ".plain-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	root := a.remote + folder + "/"
	control := filepath.Join(tmp, "control")
	if err = a.run(ctx, nil, "copy", root+p.Control, control, "--max-depth=1", "--include=*.json"); err != nil {
		return err
	}
	var m manifest
	if err = core.ReadJSON(filepath.Join(control, "manifest.json"), &m); err != nil {
		return err
	}
	if m.point != p {
		return errInvalid
	}
	size, err := m.validate(includeCode)
	if err != nil {
		return err
	}
	assets := map[string]fileInfo{}
	if mode != materialize {
		for key, info := range m.Files {
			rel := strings.TrimPrefix(info.Original, "metadata/")
			if !core.ReleasePath(rel) {
				continue
			}
			if key != "元数据/"+rel {
				return errInvalid
			}
			assets[rel] = info
			size -= info.Size
			delete(m.Files, key)
		}
	}
	if err = core.EnsureSpace(a.c, size, true); err != nil {
		return err
	}
	repo := filepath.Join(target, "repos", p.Repo)
	if err = os.MkdirAll(repo, 0700); err != nil {
		return err
	}
	for _, dir := range m.Dirs {
		if err = os.MkdirAll(filepath.Join(repo, dir), 0700); err != nil {
			return err
		}
	}
	stage := filepath.Join(tmp, "files")
	if len(m.Files) > 0 {
		list := filepath.Join(tmp, "names")
		f, err := os.Create(list)
		if err != nil {
			return err
		}
		for key := range m.Files {
			if _, err = f.WriteString(key + "\x00"); err != nil {
				f.Close()
				return err
			}
		}
		if err = f.Close(); err != nil {
			return err
		}
		if err = a.run(ctx, nil, "copy", root, stage, "--files-from0", list); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	var history []version
	for key, info := range m.Files {
		if err = ctx.Err(); err != nil {
			return err
		}
		file := filepath.Join(stage, key)
		sha, err := core.SHA256(file)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if sha != info.SHA {
			if history == nil {
				if err = a.decode(ctx, &history, "lsjson", root+"历史", "--recursive", "--files-only", "--hash", "--hash-type=MD5"); err != nil {
					return err
				}
			}
			var found string
			for _, item := range history {
				if strings.HasSuffix(item.Path, "/"+key) && safePath(item.Path) && item.Hashes.MD5 == info.MD5 {
					found = item.Path
					break
				}
			}
			if found == "" {
				return errors.New("historical file not found")
			}
			if err = os.Remove(file); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err = a.run(ctx, nil, "copyto", root+"历史/"+found, file); err != nil {
				return err
			}
			sha, err = core.SHA256(file)
			if err != nil {
				return err
			}
			if sha != info.SHA {
				return errors.New("restored checksum mismatch")
			}
		}
		out := filepath.Join(repo, info.Original)
		if err = os.MkdirAll(filepath.Dir(out), 0700); err != nil {
			return err
		}
		if err = os.Rename(file, out); err != nil {
			return err
		}
	}
	if mode != materialize {
		var sums map[string]string
		if err = core.ReadJSON(filepath.Join(repo, "metadata/checksums.json"), &sums); err != nil {
			return err
		}
		for rel, sha := range sums {
			if core.ReleasePath(rel) && (len(sha) != 64 || assets[rel].SHA != sha) {
				return errors.New("release missing from snapshot")
			}
		}
		for rel, info := range assets {
			if sums[rel] != info.SHA {
				return errors.New("release missing from metadata checksums")
			}
			if mode == readBack {
				h := sha256.New()
				if err = a.run(ctx, h, "cat", root+"元数据/"+rel, "--retries=1"); err != nil {
					return err
				}
				if hex.EncodeToString(h.Sum(nil)) != info.SHA {
					return errors.New("release readback checksum mismatch")
				}
			}
		}
	}
	if err = os.Rename(filepath.Join(control, "source.json"), filepath.Join(repo, "source.json")); err != nil {
		return err
	}
	return os.Rename(filepath.Join(control, "state.json"), filepath.Join(target, "state.json"))
}
