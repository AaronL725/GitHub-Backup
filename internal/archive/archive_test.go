package archive

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestHistory(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone unavailable")
	}
	ctx := t.Context()
	data, drive := t.TempDir(), t.TempDir()
	a := New(core.Config{DataDir: data, DriveRepository: drive, CommandTimeoutSeconds: 30, LocalStorageLimitBytes: 1 << 30})
	must(t, a.Init(ctx))
	must(t, a.Available(ctx))
	if err := a.Init(ctx); err == nil {
		t.Fatal("reinitialized nonempty archive")
	}
	repo := filepath.Join(data, "repos/42")
	must(t, core.WriteJSON(filepath.Join(data, "state.json"), map[string]int{"schema": 1}))
	must(t, core.WriteJSON(filepath.Join(repo, "source.json"), map[string]any{"id": 42, "name": "project"}))
	file := filepath.Join(repo, "metadata/export/repositories/project/issues.json")
	removed := filepath.Join(repo, "metadata/releases/42/asset.txt")
	for _, item := range []string{file, removed} {
		must(t, core.WriteJSON(item, "old"))
	}
	first, err := a.Backup(ctx, "42", "metadata", true)
	must(t, err)
	must(t, core.WriteJSON(file, "new"))
	must(t, os.Remove(removed))
	_, err = a.Backup(ctx, "42", "metadata", true)
	must(t, err)
	must(t, core.WriteJSON(filepath.Join(repo, "source.json"), map[string]any{"id": 42, "name": "renamed"}))
	partial, err := a.Backup(ctx, "42", "metadata", false)
	must(t, err)
	if _, err = a.Restore(ctx, "42", filepath.Join(data, "rejected"), partial, "metadata", false); err == nil {
		t.Fatal("incomplete point accepted")
	}
	if _, err = a.Restore(ctx, "42", filepath.Join(data, "rejected"), "latest", "", false); err == nil {
		t.Fatal("missing git point accepted")
	}
	index := filepath.Join(drive, system, "index")
	must(t, os.Rename(filepath.Join(index, "42", first+".json"), filepath.Join(index, first+".json")))
	must(t, os.Remove(filepath.Join(drive, system, "index-version.json")))
	rows, err := a.Snapshots(ctx, "")
	must(t, err)
	if len(rows) != 3 {
		t.Fatalf("migration lost records: %v", rows)
	}
	target := filepath.Join(data, "restore")
	got, err := a.Restore(ctx, "42", target, first[:12], "metadata", false)
	must(t, err)
	if got != first {
		t.Fatal("wrong point")
	}
	for _, name := range []string{file, removed} {
		var value string
		must(t, core.ReadJSON(filepath.Join(target, strings.TrimPrefix(name, data)), &value))
		if value != "old" {
			t.Fatal("wrong version", value)
		}
	}
	if _, err = a.Restore(ctx, "42", target, first, "metadata", false); err == nil {
		t.Fatal("existing restore overwritten")
	}
	must(t, os.RemoveAll(filepath.Join(drive, "renamed--42/历史")))
	bad := filepath.Join(data, "bad")
	if _, err = a.Restore(ctx, "42", bad, first, "metadata", false); err == nil {
		t.Fatal("missing historical file accepted")
	}
	if _, err = os.Stat(bad); !os.IsNotExist(err) {
		t.Fatal("partial restore visible")
	}
}

func TestDriveErrors(t *testing.T) {
	for input, want := range map[string]error{"googleapi: Error 403 storageQuotaExceeded": ErrFull, "googleapi: Error 403 userRateLimitExceeded": ErrUnavailable, "oauth2: invalid_grant": ErrUnavailable} {
		if !errors.Is(classify("copy", 1, input), want) {
			t.Error(input)
		}
	}
	if errors.Is(classify("copy", 1, "uploading filename storageQuotaExceeded failed"), ErrFull) {
		t.Fatal("mistook file name for quota failure")
	}
}

func TestUnsafeRestore(t *testing.T) {
	m := manifest{point: point{Category: "git"}, Files: map[string]fileInfo{"Git历史/x": {SHA: strings.Repeat("a", 64), MD5: strings.Repeat("b", 32), Original: "git/../other"}}}
	if _, err := m.validate(false); err == nil {
		t.Fatal("unsafe original accepted")
	}
	m.Files = map[string]fileInfo{}
	m.Dirs = []string{"git/../../other"}
	if _, err := m.validate(true); err == nil {
		t.Fatal("unsafe directory accepted")
	}
}
