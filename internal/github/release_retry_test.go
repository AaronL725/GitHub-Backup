package github

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/AaronL725/GitHub-Backup/internal/archive"
	"github.com/AaronL725/GitHub-Backup/internal/core"
)

func TestReleaseRetryExportAndRestore(t *testing.T) {
	ctx := t.Context()
	counts := map[string]int{}
	fail := true
	client := newTestClient(t, false, func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/repos/alice/demo/releases":
			return 200, "[{\"id\":1}]"
		case "/repos/alice/demo/releases/1/assets":
			return 200, fmt.Sprintf("[{\"id\":2,\"size\":3,\"digest\":\"sha256:%x\"},{\"id\":3,\"size\":3,\"digest\":\"sha256:%x\"}]", sha256.Sum256([]byte("one")), sha256.Sum256([]byte("two")))
		case "/repos/alice/demo/releases/assets/2":
			counts["one"]++
			return 200, "one"
		case "/repos/alice/demo/releases/assets/3":
			counts["two"]++
			if fail {
				return 200, "bad"
			}
			return 200, "two"
		default:
			return 200, "[]"
		}
	})
	c := client.cfg
	c.DriveRepository = t.TempDir()
	a := archive.New(c)
	requireOK(t, a.Init(ctx))
	repo := object{"name": "demo", "id": 42, "full_name": "alice/demo", "has_issues": false}
	root := filepath.Join(c.DataDir, "repos/42/metadata")
	requireOK(t, core.WriteJSON(filepath.Join(c.DataDir, "state.json"), object{}))
	requireOK(t, core.WriteJSON(filepath.Join(c.DataDir, "repos/42/source.json"), repo))
	export := func(ctx context.Context) error {
		return client.Export(ctx, repo, root, true, a.ReleaseSink("42", "demo"))
	}
	if export(ctx) == nil {
		t.Fatal("accepted bad second asset")
	}
	requireOK(t, os.RemoveAll(root))
	fail = false
	requireOK(t, export(ctx))
	_, err := ValidateMetadata(root)
	requireOK(t, err)
	requireOK(t, VerifyCache(root))
	if VerifyChecksums(root) == nil {
		t.Fatal("cache accepted as a full restore")
	}
	if counts["one"] != 1 || counts["two"] != 2 {
		t.Fatalf("wrong download counts: %v", counts)
	}
	snap, err := a.Backup(ctx, "42", "metadata", true)
	requireOK(t, err)
	target := filepath.Join(t.TempDir(), "out")
	_, err = a.Restore(ctx, "42", target, snap, "metadata", true)
	requireOK(t, err)
	requireOK(t, VerifyChecksums(filepath.Join(target, "repos/42/metadata")))
}
