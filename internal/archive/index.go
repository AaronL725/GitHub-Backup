package archive

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

var (
	validRepo  = regexp.MustCompile(`^[1-9][0-9]*$`)
	validPoint = regexp.MustCompile(`^[a-f0-9]{32}$`)
	errInvalid = errors.New("invalid archive entry")
)

func safePath(s string) bool  { return s != "." && fs.ValidPath(s) && !strings.ContainsRune(s, 0) }
func validKind(s string) bool { return s == "git" || s == "metadata" }

type point struct {
	ID       string `json:"id"`
	Repo     string `json:"repo_id"`
	Category string `json:"category"`
	Complete bool   `json:"complete"`
	At       string `json:"time"`
	Control  string `json:"control"`
}

func (p point) valid() bool {
	_, err := time.Parse(time.RFC3339Nano, p.At)
	return err == nil && validRepo.MatchString(p.Repo) && validPoint.MatchString(p.ID) && validKind(p.Category) && strings.HasPrefix(p.Control, "恢复点/") && safePath(p.Control)
}

func (a *Archive) migrate(ctx context.Context, dir string) error {
	var version struct{ Version int }
	err := a.read(ctx, system+"index-version.json", &version)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if version.Version == 2 {
		return nil
	}
	if version.Version > 2 {
		return errInvalid
	}
	old, next := filepath.Join(dir, "old"), filepath.Join(dir, "next")
	if err = a.run(ctx, nil, "copy", a.remote+system+"index", old, "--max-depth=1", "--include=*.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	files, err := filepath.Glob(filepath.Join(old, "*.json"))
	if err != nil {
		return err
	}
	for _, name := range files {
		var p point
		if err = core.ReadJSON(name, &p); err != nil {
			return err
		}
		if !p.valid() {
			return errInvalid
		}
		if err = core.WriteJSON(filepath.Join(next, p.Repo, p.ID+".json"), p); err != nil {
			return err
		}
	}
	if len(files) > 0 {
		if err = a.run(ctx, nil, "copy", next, a.remote+system+"index", "--checksum"); err != nil {
			return err
		}
	}
	return a.put(ctx, dir, system+"index-version.json", map[string]int{"version": 2})
}

func (a *Archive) points(ctx context.Context, rid string) ([]point, error) {
	if rid != "" && !validRepo.MatchString(rid) {
		return nil, errInvalid
	}
	tmp, err := os.MkdirTemp(a.c.DataDir, ".plain-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err = a.migrate(ctx, tmp); err != nil {
		return nil, err
	}
	prefix, pattern := system+"index", "*/*.json"
	if rid != "" {
		prefix += "/" + rid
		pattern = "*.json"
	}
	dir := filepath.Join(tmp, "points")
	if err = a.run(ctx, nil, "copy", a.remote+prefix, dir, "--include="+pattern); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	names, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return nil, err
	}
	points := make([]point, 0, len(names))
	for _, name := range names {
		var p point
		if err = core.ReadJSON(name, &p); err != nil {
			return nil, err
		}
		expected := rid
		if rid == "" {
			expected = filepath.Base(filepath.Dir(name))
		}
		if !p.valid() || p.Repo != expected || filepath.Base(name) != p.ID+".json" {
			return nil, errInvalid
		}
		points = append(points, p)
	}
	slices.SortStableFunc(points, func(a, b point) int {
		ta, _ := time.Parse(time.RFC3339Nano, a.At)
		tb, _ := time.Parse(time.RFC3339Nano, b.At)
		return tb.Compare(ta)
	})
	return points, nil
}

func (a *Archive) Snapshots(ctx context.Context, rid string) ([]map[string]any, error) {
	points, err := a.points(ctx, rid)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0, len(points))
	for _, p := range slices.Backward(points) {
		rows = append(rows, map[string]any{"id": p.ID, "repo_id": p.Repo, "category": p.Category, "complete": p.Complete, "time": p.At, "control": p.Control})
	}
	return rows, nil
}

func (a *Archive) selectPoints(ctx context.Context, rid, snapshot, kind string) ([]point, error) {
	if !validRepo.MatchString(rid) || kind != "" && !validKind(kind) {
		return nil, errInvalid
	}
	var candidates []point
	if validPoint.MatchString(snapshot) {
		var p point
		err := a.read(ctx, system+"index/"+rid+"/"+snapshot+".json", &p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			if !p.valid() || p.ID != snapshot || p.Repo != rid {
				return nil, errInvalid
			}
			candidates = []point{p}
		}
	}
	if candidates == nil {
		var err error
		candidates, err = a.points(ctx, rid)
		if err != nil {
			return nil, err
		}
	}
	selected := map[string]point{}
	for _, p := range candidates {
		if p.Complete && (kind == "" || p.Category == kind) && (snapshot == "latest" || strings.HasPrefix(p.ID, snapshot)) && selected[p.Category].ID == "" {
			selected[p.Category] = p
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("no matching complete restore point")
	}
	if kind == "" && snapshot == "latest" && len(selected) != 2 {
		return nil, errors.New("both Git and metadata are required, select a category to restore only one")
	}
	var chosen []point
	for _, k := range []string{"git", "metadata"} {
		if p, ok := selected[k]; ok {
			chosen = append(chosen, p)
		}
	}
	return chosen, nil
}
