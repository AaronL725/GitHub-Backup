package backup

import (
	"errors"
	"github.com/AaronL725/GitHub-Backup/internal/core"
	"github.com/AaronL725/GitHub-Backup/internal/github"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (*controller, *repo) {
	t.Helper()
	c := core.Config{DataDir: t.TempDir(), DriveRepository: t.TempDir(), CommandTimeoutSeconds: 90}
	b, err := newController(c)
	must(t, err)
	b.report = &Report{Kind: "metadata", Errors: []Issue{}}
	r := &repo{Name: "demo", FullName: "owner/demo", Source: object{"id": 42, "name": "demo", "full_name": "owner/demo", "owner": object{"login": "owner"}, "default_branch": "main"}, Status: "accessible"}
	b.s.Repos["42"] = r
	return b, r
}
func TestRollbackKeepsImmutableRelease(t *testing.T) {
	b, _ := fixture(t)
	dir := b.dir("42", "metadata")
	base := b.dir("42", ".metadata-baseline")
	original := filepath.Join(dir, "releases", "payload.zip")
	must(t, core.WriteFile(original, []byte("old")))
	must(t, linkTree(dir, base))
	before, err := os.Stat(original)
	must(t, err)
	linked, err := os.Stat(filepath.Join(base, "releases", "payload.zip"))
	must(t, err)
	if !os.SameFile(before, linked) {
		t.Fatal("baseline copied asset")
	}
	must(t, core.WriteFile(original, []byte("new")))
	must(t, b.recoverBaseline("42"))
	got, err := os.ReadFile(original)
	must(t, err)
	if string(got) != "old" {
		t.Fatal(string(got))
	}
	must(t, linkTree(dir, base))
	must(t, core.WriteFile(original, []byte("new")))
	must(t, core.WriteJSON(b.dir("42", "metadata-transaction.json"), object{"ready": true}))
	must(t, b.recoverBaseline("42"))
	got, err = os.ReadFile(original)
	must(t, err)
	if string(got) != "new" {
		t.Fatal(string(got))
	}
}
func TestArchiveOfflineAndResume(t *testing.T) {
	b, r := fixture(t)
	ctx := t.Context()
	must(t, b.drive.Init(ctx))
	b.unavailable = errors.New("offline")
	for i, value := range []string{"one", "two"} {
		must(t, b.begin("42", r, "metadata", false))
		r.Pending.Started = time.Now().UTC().Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		dir := b.dir("42", "metadata")
		must(t, core.WriteJSON(filepath.Join(dir, "export", "repositories", "demo", "issues", "1.json"), object{"title": value}))
		_, err := github.ValidateMetadata(dir)
		must(t, err)
		if err = b.ready(ctx, "42", r); !errors.Is(err, b.unavailable) || !r.Queued || !r.MetaLocal || r.Pending != nil {
			t.Fatalf("did not queue: %v", err)
		}
	}
	b.unavailable = nil
	must(t, b.drain(ctx))
	if r.Queued || r.MetaLocal || r.MetaSnapshot == "" || len(b.report.Errors) > 0 {
		t.Fatalf("drain failed: %+v", b.report)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	_, err := b.drive.Restore(ctx, "42", dest, r.MetaSnapshot, "metadata", false)
	must(t, err)
	must(t, verifyTree(ctx, b.c, dest, "42", "metadata", true))
	var item object
	must(t, core.ReadJSON(filepath.Join(dest, "repos", "42", "metadata", "export", "repositories", "demo", "issues", "1.json"), &item))
	if item["title"] != "two" {
		t.Fatal("wrong restore point")
	}
}
func TestPreserveAndEvict(t *testing.T) {
	b, r := fixture(t)
	b.c.EvictCompletedCache = true
	r.MetaSnapshot = "latest"
	r.Queued = true
	path := b.dir("42", "metadata/checksums.json")
	must(t, core.WriteJSON(path, object{}))
	if !errors.Is(b.space(1<<60, ""), core.ErrSpace) || !exists(path) {
		t.Fatal("lost queued version")
	}
	r.Queued = false
	if !errors.Is(b.space(1<<60, ""), core.ErrSpace) || exists(path) {
		t.Fatal("expected cache eviction")
	}
}
func TestGitRoundTrip(t *testing.T) {
	b, r := fixture(t)
	ctx := t.Context()
	src := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, data)
		}
	}
	run("init", "-b", "main")
	must(t, core.WriteFile(filepath.Join(src, "README"), []byte("test")))
	run("add", ".")
	run("-c", "user.name=Tester", "-c", "user.email=test@example.invalid", "commit", "-m", "test")
	run("tag", "v1")
	run("update-ref", "refs/pull/1/head", "HEAD")
	must(t, b.drive.Init(ctx))
	must(t, b.begin("42", r, "git", false))
	m := manifest{Branch: "main", WikiStatus: "disabled", WikiRefs: refs{}}
	dir := b.dir("42", "git")
	must(t, b.fetch(ctx, dir, src, &m))
	must(t, b.reader.verify(ctx, dir, m))
	if len(m.Refs) != 3 || m.Refs["refs/backup/pr/1/head"] == "" {
		t.Fatal(m.Refs)
	}
	must(t, core.WriteJSON(filepath.Join(dir, "manifest.json"), m))
	must(t, b.ready(ctx, "42", r))
	if !r.Publish || r.GitSnapshot == "" {
		t.Fatal("capture not acknowledged")
	}
	dest := filepath.Join(t.TempDir(), "restore")
	_, err := b.drive.Restore(ctx, "42", dest, r.GitSnapshot, "git", true)
	must(t, err)
	must(t, verifyTree(ctx, b.c, dest, "42", "git", true))
	m.Refs["refs/heads/main"] = "wrong"
	if b.reader.verify(ctx, dir, m) == nil {
		t.Fatal("invalid refs accepted")
	}
}
func TestGuardCredentials(t *testing.T) {
	t.Setenv("GHBACKUP_TOKEN", "fixture")
	for _, host := range []string{"github.com.evil", "github.com"} {
		var out strings.Builder
		Credential(strings.NewReader("protocol=https\nhost="+host+"\n\n"), &out)
		if strings.Contains(out.String(), "fixture") != (host == "github.com") {
			t.Fatal(host)
		}
	}
	b, r := fixture(t)
	r.Source["clone_url"] = "https://other.invalid/owner/demo.git"
	if _, err := cloneURL(r.Source); err == nil {
		t.Fatal("foreign URL accepted")
	}
	if b.reader.do(t.Context(), "push", "--dry-run") == nil {
		t.Fatal("read-only guard missing")
	}
}
func TestMissingQueueOnlyBlocksAffectedRepo(t *testing.T) {
	b, r := fixture(t)
	r.Queued = true
	b.s.Repos["55"] = &repo{}
	must(t, b.drain(t.Context()))
	if !r.Queued || !b.blocked["42"] || b.blocked["55"] || len(b.report.Errors) != 1 {
		t.Fatal("queue isolation failed")
	}
}

func TestInterruptedMetadataDoesNotQueueBaseline(t *testing.T) {
	b, r := fixture(t)
	b.c.EvictCompletedCache = true
	r.MetaSnapshot = "old"
	b.unavailable = errors.New("offline")
	dir := b.dir("42", "metadata")
	path := filepath.Join(dir, "file")
	must(t, core.WriteFile(path, []byte("old")))
	_, err := github.ValidateMetadata(dir)
	must(t, err)
	must(t, linkTree(dir, b.dir("42", ".metadata-baseline")))
	must(t, b.begin("42", r, "metadata", true))
	must(t, core.WriteFile(path, []byte("new")))
	must(t, b.flush(t.Context(), "42", r))
	got, err := os.ReadFile(path)
	must(t, err)
	if string(got) != "old" || r.Pending != nil || r.Queued || r.MetaSnapshot != "old" || !r.MetaForce {
		t.Fatal("incomplete metadata replaced the baseline or entered the upload queue")
	}
}
