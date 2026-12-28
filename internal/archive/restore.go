package archive

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

func (a *Archive) Restore(ctx context.Context, rid, target, snapshot, category string, includeCode bool) (string, error) {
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
		if err = a.restorePoint(ctx, folder, target, p, includeCode); err != nil {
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

func (a *Archive) restorePoint(ctx context.Context, folder, target string, p point, includeCode bool) error {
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
	if err = os.Rename(filepath.Join(control, "source.json"), filepath.Join(repo, "source.json")); err != nil {
		return err
	}
	return os.Rename(filepath.Join(control, "state.json"), filepath.Join(target, "state.json"))
}
