package archive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

func TestReleaseCacheAndReadback(t *testing.T) {
	ctx := t.Context()
	data, drive := t.TempDir(), t.TempDir()
	a := New(core.Config{DataDir: data, DriveRepository: drive, CommandTimeoutSeconds: 30})
	must(t, a.Init(ctx))
	repo := filepath.Join(data, "repos/42")
	must(t, core.WriteJSON(filepath.Join(data, "state.json"), map[string]int{"schema": 1}))
	must(t, core.WriteJSON(filepath.Join(repo, "source.json"), map[string]any{"id": 42, "name": "demo"}))
	const rel = "releases/1/2.bin"
	src := filepath.Join(repo, "metadata", rel)
	must(t, core.WriteFile(src, []byte("good")))
	digest, err := core.SHA256(src)
	must(t, err)
	must(t, core.WriteJSON(filepath.Join(repo, "metadata/checksums.json"), map[string]string{rel: digest}))
	first, err := a.Backup(ctx, "42", "metadata", true)
	must(t, err)
	must(t, os.RemoveAll(filepath.Join(repo, "metadata")))
	sparse := filepath.Join(data, "cache")
	must(t, a.RestoreMetadata(ctx, "42", sparse, first, false))
	must(t, os.Rename(filepath.Join(sparse, "repos/42/metadata"), filepath.Join(repo, "metadata")))
	if _, err = os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("cache materialized release", err)
	}
	second, err := a.Backup(ctx, "42", "metadata", true)
	must(t, err)
	target := filepath.Join(data, "full")
	_, err = a.Restore(ctx, "42", target, second, "metadata", true)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(target, "repos/42/metadata", rel))
	must(t, err)
	if string(got) != "good" {
		t.Fatal("lost asset during sparse backup")
	}
	must(t, a.RestoreMetadata(ctx, "42", filepath.Join(data, "check"), second, true))
	dest := filepath.Join(drive, "demo--42/元数据", rel)
	must(t, core.WriteFile(dest, []byte("evil")))
	if a.RestoreMetadata(ctx, "42", filepath.Join(data, "bad"), second, true) == nil {
		t.Fatal("accepted same-size corruption")
	}
	if _, err = a.Backup(ctx, "42", "metadata", true); err == nil {
		t.Fatal("published corrupt asset")
	}
	must(t, os.Remove(dest))
	if _, err = a.Backup(ctx, "42", "metadata", true); err == nil {
		t.Fatal("published missing asset")
	}
	points, err := a.Snapshots(ctx, "42")
	must(t, err)
	if len(points) != 2 {
		t.Fatal("failed publication advanced index")
	}
}

func TestReleaseSinkRetryAndHistory(t *testing.T) {
	ctx := t.Context()
	data, drive := t.TempDir(), t.TempDir()
	a := New(core.Config{DataDir: data, DriveRepository: drive, CommandTimeoutSeconds: 30})
	must(t, a.Init(ctx))
	repo := filepath.Join(data, "repos/42")
	must(t, core.WriteJSON(filepath.Join(data, "state.json"), map[string]int{"schema": 1}))
	must(t, core.WriteJSON(filepath.Join(repo, "source.json"), map[string]any{"id": 42, "name": "demo"}))
	const rel = "releases/3/4.bin"
	src := filepath.Join(repo, "metadata", rel)
	var first string
	for _, value := range []string{"good", "next"} {
		must(t, core.WriteFile(src, []byte(value)))
		sha, err := core.SHA256(src)
		must(t, err)
		sink := a.ReleaseSink("42", "demo")
		ok, err := sink(ctx, rel, "", sha, 4)
		must(t, err)
		if ok {
			t.Fatal("reused absent or wrong content")
		}
		ok, err = sink(ctx, rel, src, sha, 4)
		must(t, err)
		if !ok {
			t.Fatal("upload failed")
		}
		must(t, os.Remove(src))
		ok, err = a.ReleaseSink("42", "demo")(ctx, rel, "", sha, 4)
		must(t, err)
		if !ok {
			t.Fatal("retry missed previously verified file")
		}
		must(t, core.WriteJSON(filepath.Join(repo, "metadata/checksums.json"), map[string]string{rel: sha}))
		point, err := a.Backup(ctx, "42", "metadata", true)
		must(t, err)
		if first == "" {
			first = point
		}
	}
	target := filepath.Join(data, "previous")
	_, err := a.Restore(ctx, "42", target, first, "metadata", true)
	must(t, err)
	old, err := os.ReadFile(filepath.Join(target, "repos/42/metadata", rel))
	must(t, err)
	if string(old) != "good" {
		t.Fatal("previous release lost")
	}
}
