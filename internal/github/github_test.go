package github

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func newTestClient(t *testing.T, writable bool, respond func(*http.Request) (int, string)) *Client {
	t.Helper()
	c := New(core.Config{DataDir: t.TempDir(), SourceOwner: "alice", SourceToken: "readonly", DestinationToken: "write", DestinationOwner: "bob", DestinationWriteCooldownSeconds: 1800, HTTPTimeoutSeconds: 5}, writable)
	c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		status, data := respond(r)
		return &http.Response{StatusCode: status, Request: r, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(data)), ContentLength: int64(len(data))}, nil
	})
	return c
}
func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func TestMutationSafety(t *testing.T) {
	ctx := t.Context()
	paths := []string{}
	c := newTestClient(t, false, func(r *http.Request) (int, string) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Method == "GET" {
			return 200, `{"id":77}`
		}
		return 403, `{"message":"You have exceeded a secondary rate limit"}`
	})
	if _, err := c.Call(ctx, "PATCH", "/repos/bob/x", object{"name": "foo"}); !errors.Is(err, errDenied) {
		t.Fatal(err)
	}
	c.writable = true
	for _, req := range []struct {
		method, path string
		body         object
	}{
		{"POST", "/user/repos", object{"private": false, "name": "x"}},
		{"PATCH", "/repos/bob/x", object{"private": false}},
		{"PATCH", "/repos/alice/x", object{"name": "b"}},
		{"DELETE", "/repos/bob/x", nil},
		{"PUT", "/repos/bob/x/actions/permissions", object{"enabled": true}},
	} {
		if _, err := c.Call(ctx, req.method, req.path, req.body); !errors.Is(err, errDenied) {
			t.Fatal(req, err)
		}
	}
	c.cfg.ProtectedDestinationIDs = []int64{77}
	if _, err := c.Call(ctx, "PATCH", "/repos/bob/x", object{"name": "foo"}); err == nil {
		t.Fatal("protected repository renamed")
	}
	for range 2 {
		if _, err := c.Call(ctx, "POST", "/user/repos", object{"private": true, "name": "foo"}); !errors.Is(err, ErrCooldown) {
			t.Fatal(err)
		}
	}
	if got := strings.Join(paths, ","); got != "GET /repos/bob/x,POST /user/repos" {
		t.Fatal(got)
	}
}
func TestRedirect(t *testing.T) {
	first, err := http.NewRequest("GET", api+"/download", nil)
	requireOK(t, err)
	for _, addr := range []string{"http://github.com/download", "https://github.com.example.org/", "https://unrelated.example.org/", "https://release-assets.githubusercontent.com/a"} {
		r, err := http.NewRequest("GET", addr, nil)
		requireOK(t, err)
		r.Header.Set("Authorization", "Bearer test")
		err = redirect(r, []*http.Request{first})
		if strings.Contains(addr, "release-assets") {
			requireOK(t, err)
			if r.Header.Get("Authorization") != "" {
				t.Fatal("cross-host authorization header retained")
			}
		} else if err == nil {
			t.Fatal(addr)
		}
	}
}
func TestPagination(t *testing.T) {
	c := newTestClient(t, false, func(r *http.Request) (int, string) {
		if r.URL.Query().Get("affiliation") != "owner" || r.Header.Get("Authorization") != "Bearer readonly" {
			t.Fatal("query or auth lost")
		}
		if r.URL.Query().Get("page") == "1" {
			return 200, "[" + strings.Repeat("{},", 99) + "{}]"
		}
		return 200, `[{"id":1}]`
	})
	page, err := c.Pages(t.Context(), "/user/repos?affiliation=owner")
	requireOK(t, err)
	if len(page) != 101 {
		t.Fatal(len(page))
	}
}
func TestAtomicAsset(t *testing.T) {
	fetches := 0
	data := "good"
	ctx := t.Context()
	c := newTestClient(t, false, func(r *http.Request) (int, string) { fetches++; return 200, data })
	path := filepath.Join(c.cfg.DataDir, "5.bin")
	asset := object{"id": 5, "size": 4, "name": "asset", "updated_at": "old", "digest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data)))}
	for range 2 {
		requireOK(t, c.asset(ctx, api+"/asset", path, asset, ""))
	}
	if fetches != 1 {
		t.Fatal(fetches)
	}
	snapshot := path + ".bak"
	requireOK(t, os.Link(path, snapshot))
	asset["updated_at"] = "new"
	for _, data = range []string{"x", "wrong", "evil"} {
		if err := c.asset(ctx, api+"/asset", path, asset, ""); err == nil {
			t.Fatal("accepted corrupted asset")
		}
		b, err := os.ReadFile(path)
		requireOK(t, err)
		if string(b) != "good" {
			t.Fatal("overwrote live asset")
		}
	}
	data = "next"
	asset["digest"] = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data)))
	requireOK(t, c.asset(ctx, api+"/asset", path, asset, ""))
	old, err := os.ReadFile(snapshot)
	requireOK(t, err)
	if string(old) != "good" {
		t.Fatal("overwrote rollback link")
	}
	c.cfg.MinimumFreeBytes = 1 << 62
	if _, _, err := c.download(ctx, api+"/asset", path, 4, ""); !errors.Is(err, core.ErrSpace) {
		t.Fatal(err)
	}
	partials, err := filepath.Glob(filepath.Join(c.cfg.DataDir, ".write-*"))
	requireOK(t, err)
	if len(partials) != 0 {
		t.Fatal(partials)
	}
}
func TestExportCompatibility(t *testing.T) {
	attachments := 0
	c := newTestClient(t, false, func(r *http.Request) (int, string) {
		if r.Method == "POST" {
			var body object
			requireOK(t, json.NewDecoder(r.Body).Decode(&body))
			switch body["query"] {
			case crossRefs:
				return 200, `{"data":{"repository":{"issues":{"nodes":[{"number":1,"timelineItems":{"totalCount":1,"nodes":[{"createdAt":"2026-02-02T00:00:00Z"}]}}],"pageInfo":{"hasNextPage":false}}}}}`
			case discussionList:
				return 200, `{"data":{"repository":{"discussions":{"nodes":[{"number":3}],"pageInfo":{"hasNextPage":false}}}}}`
			case discussionQuery:
				return 200, `{"data":{"repository":{"discussion":{"number":3,"comments":{"nodes":[{"id":"c","replies":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"abc"}}}],"pageInfo":{"hasNextPage":false}}}}}}`
			case moreReplies:
				return 200, `{"data":{"node":{"replies":{"nodes":[{"body":"reply"}],"pageInfo":{"hasNextPage":false}}}}}`
			default:
				t.Fatal("unexpected source POST")
			}
		}
		switch strings.TrimPrefix(r.URL.Path, "/repos/alice/test") {
		case "/labels":
			return 200, `[{"name":"a"}]`
		case "/milestones":
			return 200, `[{"number":4}]`
		case "/issues/1/timeline":
			if attachments > 0 {
				return 200, `[{"event":"cross-referenced","created_at":"2026-02-02T00:00:00Z"},{"event":"commented"}]`
			}
			return 200, "[]"
		case "/issues":
			if r.URL.Query().Has("since") {
				return 200, "[]"
			}
			return 200, `[{"number":1,"body":"[title](https://github.com/user-attachments/assets/file.png)"},{"number":2,"pull_request":{}}]`
		case "/user-attachments/assets/file.png":
			attachments++
			return 200, "png"
		case "/pulls":
			return 200, `[{"number":2}]`
		case "/pulls/2":
			return 200, `{"number":2,"merged":true}`
		case "/releases":
			return 200, `[{"id":5}]`
		case "/releases/5/assets":
			return 200, `[{"id":6,"name":"../bad","size":3}]`
		case "/releases/assets/6":
			return 200, "bin"
		default:
			return 200, "[]"
		}
	})
	root := c.cfg.DataDir
	repo := object{"name": "test", "full_name": "alice/test", "has_discussions": true}
	for _, full := range []bool{true, false} {
		requireOK(t, c.Export(t.Context(), repo, root, full, nil))
		_, err := ValidateMetadata(root)
		requireOK(t, err)
		requireOK(t, VerifyChecksums(root))
	}
	issue, err := os.ReadFile(filepath.Join(root, "export/repositories/test/issues/1.json"))
	requireOK(t, err)
	if !strings.Contains(string(issue), "cross-referenced") || strings.Contains(string(issue), "commented") {
		t.Fatal(string(issue))
	}
	if attachments != 1 {
		t.Fatal(attachments)
	}
	for _, path := range []string{"labels/labels.json", "milestones/4.json", "issues/1.json", "issues/attachments/1/file.png", "pulls/2.json", "discussions/3.json"} {
		if _, err := os.Stat(filepath.Join(root, "export/repositories/test", path)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "releases/5/6.bin")); err != nil {
		t.Fatal(err)
	}
	discussion, err := os.ReadFile(filepath.Join(root, "export/repositories/test/discussions/3.json"))
	requireOK(t, err)
	if !strings.Contains(string(discussion), `"reply_count":1`) {
		t.Fatal(string(discussion))
	}
}
func TestVerifyAndRecoverLegacyRename(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "export/repositories/before/pulls/1.json")
	requireOK(t, core.WriteJSON(src, object{"number": 1}))
	hash, err := core.SHA256(src)
	requireOK(t, err)
	requireOK(t, core.WriteJSON(filepath.Join(root, "metadata-rename.json"), object{"old": "before", "new": "after", "inventories": object{"checksums.json": object{"export/repositories/after/pulls/1.json": hash}}}))
	requireOK(t, RecoverRename(root))
	requireOK(t, VerifyChecksums(root))
	requireOK(t, core.WriteJSON(strings.Replace(src, "before", "after", 1), object{"number": 2}))
	if VerifyChecksums(root) == nil {
		t.Fatal("checksum mismatch accepted")
	}
	requireOK(t, os.Symlink(t.TempDir(), filepath.Join(root, "unsafe")))
	if _, err := ValidateMetadata(root); err == nil {
		t.Fatal("symlink accepted")
	}
}
func TestCancelledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := newTestClient(t, false, func(r *http.Request) (int, string) { cancel(); return 503, "" })
	c.cfg.APIRetries = 10
	if _, err := c.Get(ctx, "/user"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestPrivateImage(t *testing.T) {
	c := newTestClient(t, false, func(r *http.Request) (int, string) {
		switch r.URL.Host {
		case "github.com":
			return 404, "unavailable"
		case "api.github.com":
			if r.URL.Path != "/markdown" || r.Method != "POST" {
				t.Fatal("expected Markdown rendering")
			}
			return 200, `<img src="https://private-user-images.githubusercontent.com/example?jwt=ephemeral">`
		case "private-user-images.githubusercontent.com":
			if r.Header.Get("Authorization") != "" {
				t.Fatal("source credential leaked")
			}
			return 200, "image"
		}
		return 500, "unexpected host"
	})
	e := exporter{Client: c, fullName: "alice/test"}
	dir := c.cfg.DataDir
	requireOK(t, e.attachments(t.Context(), dir, "issue", 1, object{"body": "https://github.com/user-attachments/assets/image"}))
	doc, err := os.ReadFile(filepath.Join(dir, "attachments/1/manifest.json"))
	requireOK(t, err)
	if strings.Contains(string(doc), "ephemeral") {
		t.Fatal("signed URL stored in manifest")
	}
}
func TestRetryAndRedaction(t *testing.T) {
	calls := 0
	c := newTestClient(t, false, func(r *http.Request) (int, string) {
		calls++
		if calls == 1 {
			return 503, "secret"
		}
		if calls == 2 {
			return 200, `{"id":1}`
		}
		return 401, "secret"
	})
	c.cfg.APIRetries = 1
	if _, err := c.Get(t.Context(), "/user"); err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	if _, err := c.Get(t.Context(), "/user"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

func TestLegacyReleaseReplacement(t *testing.T) {
	id := 4
	payload := "new"
	downloads := 0
	c := newTestClient(t, false, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/repos/alice/sample/releases":
			return 200, `[{"id":2,"tag_name":"v1"}]`
		case "/repos/alice/sample/releases/2/assets":
			return 200, fmt.Sprintf(`[{"id":%d,"name":"file","size":3,"updated_at":"old","digest":null}]`, id)
		case "/repos/alice/sample/releases/assets/5":
			downloads++
			return 200, payload
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
			return 500, ""
		}
	})
	root := c.cfg.DataDir
	dir := filepath.Join(root, "releases")
	old := filepath.Join(dir, "2", "4.bin")
	requireOK(t, core.WriteFile(old, []byte("old")))
	digest := sha256.Sum256([]byte("old"))
	requireOK(t, core.WriteFile(filepath.Join(dir, "2", "4.json"), []byte(fmt.Sprintf(`{"identity":{"id":4,"name":"file","size":3,"updated_at":"old","digest":null},"sha256":"%x"}`, digest))))
	index := filepath.Join(dir, "inventory.json")
	requireOK(t, core.WriteFile(index, []byte(`{"release_ids":[2],"assets":[{"release_id":2,"asset_id":4,"original_name":"file","path":"2/4.bin"}]}`)))
	_, err := ValidateMetadata(root)
	requireOK(t, err)
	requireOK(t, VerifyChecksums(root))
	syncRelease := func() error { return c.releases(t.Context(), "/repos/alice/sample", dir, nil) }
	requireOK(t, syncRelease())
	if downloads != 0 {
		t.Fatal("downloaded unchanged legacy release")
	}
	before, err := os.ReadFile(index)
	requireOK(t, err)
	id = 5
	payload = "x"
	if syncRelease() == nil {
		t.Fatal("truncated replacement accepted")
	}
	after, err := os.ReadFile(index)
	requireOK(t, err)
	if string(before) != string(after) {
		t.Fatal("inventory changed on failed download")
	}
	payload = "new"
	requireOK(t, syncRelease())
	inventory, err := os.ReadFile(index)
	requireOK(t, err)
	if !strings.Contains(string(inventory), `"path":"2/5.bin"`) || strings.Contains(string(inventory), "2/4.bin") {
		t.Fatal(string(inventory))
	}
	for file, want := range map[string]string{old: "old", filepath.Join(dir, "2", "5.bin"): "new"} {
		got, err := os.ReadFile(file)
		requireOK(t, err)
		if string(got) != want {
			t.Fatal("release content mismatch")
		}
	}
	_, err = ValidateMetadata(root)
	requireOK(t, err)
	requireOK(t, VerifyChecksums(root))
}
func TestAttachmentRetryReplacesFailedRecord(t *testing.T) {
	c := newTestClient(t, false, func(r *http.Request) (int, string) { return 200, "ok" })
	dir := c.cfg.DataDir
	addr := "https://github.com/user-attachments/assets/.write-old"
	path := filepath.Join(dir, "attachments/1/manifest.json")
	requireOK(t, core.WriteJSON(path, object{"attachments": []object{{"url": addr, "success": false}}}))
	e := exporter{Client: c, fullName: "alice/test"}
	requireOK(t, e.attachments(t.Context(), dir, "issue", 1, object{"body": addr}))
	_, err := ValidateMetadata(dir)
	requireOK(t, err)
	var m manifest
	requireOK(t, core.ReadJSON(path, &m))
	if len(m.Attachments) != 1 || !m.Attachments[0].Success {
		t.Fatal("failed attachment was not replaced")
	}
}
