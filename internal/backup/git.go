package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type refs = map[string]string
type manifest struct {
	Refs       refs     `json:"refs"`
	WikiRefs   refs     `json:"wiki_refs"`
	WikiStatus string   `json:"wiki_status"`
	Branch     string   `json:"default_branch"`
	LFS        []string `json:"lfs"`
}
type git struct {
	c     core.Config
	token string
	guard func() error
}

// Only the Git credential protocol can read the token. Never include it in a URL.
func Credential(input io.Reader, output io.Writer) {
	fields := map[string]string{}
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		if scanner.Text() == "" {
			break
		}
		k, v, _ := strings.Cut(scanner.Text(), "=")
		fields[k] = v
	}
	if scanner.Err() == nil && fields["protocol"] == "https" && fields["host"] == "github.com" {
		fmt.Fprintln(output, "username=x-access-token\npassword="+os.Getenv("GHBACKUP_TOKEN"))
	}
}

var validFullName = regexp.MustCompile(`^[a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+$`)

func cloneURL(repo object) (string, error) {
	full := str(repo, "full_name")
	name := str(repo, "name")
	owner, _ := repo["owner"].(object)
	url := "https://github.com/" + full + ".git"
	if !validFullName.MatchString(full) || full != str(owner, "login")+"/"+name || name == "." || name == ".." || repo["clone_url"] != nil && repo["clone_url"] != url {
		return "", errors.New("inconsistent repository identity")
	}
	return url, nil
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > 32<<20-b.Len() {
		return 0, errors.New("Git output limit exceeded")
	}
	return b.Buffer.Write(p)
}

func (g git) run(ctx context.Context, args ...string) (string, error) {
	if slices.Contains(args, "push") {
		if g.guard == nil {
			return "", errors.New("write attempted on read-only account")
		}
		if err := g.guard(); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(g.c.CommandTimeoutSeconds)*time.Second)
	defer cancel()
	flags := []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "core.hooksPath=/dev/null", "-c", "pack.threads=1", "-c", "pack.windowMemory=48m", "-c", "pack.deltaCacheSize=24m", "-c", "lfs.concurrenttransfers=2", "-c", "http.lowSpeedLimit=64", "-c", "http.lowSpeedTime=90"}
	cmd := core.Command(ctx, "git", append(flags, args...)...)
	if g.token != "" {
		self, err := os.Executable()
		if err != nil {
			return "", err
		}
		cmd.Env = append(cmd.Env, "GHBACKUP_TOKEN="+g.token, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=", "GIT_CONFIG_KEY_1=credential.helper", "GIT_CONFIG_VALUE_1=!'"+strings.ReplaceAll(self, "'", "'\\''")+"' credential")
	}
	var stdout limitedBuffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		op := args[0]
		if op == "-C" {
			op = args[2]
		}
		if op == "-c" {
			op = "lfs"
		}
		return "", fmt.Errorf("git %s failed (%w)", op, err)
	}
	return stdout.String(), nil
}
func (g git) do(ctx context.Context, args ...string) error { _, err := g.run(ctx, args...); return err }
func (g git) local(ctx context.Context, dir string) (refs, error) {
	out, err := g.run(ctx, "-C", dir, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return nil, err
	}
	result := refs{}
	for line := range strings.Lines(out) {
		name, oid, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		if !ok {
			return nil, errors.New("invalid local ref")
		}
		result[name] = oid
	}
	return result, nil
}
func (g git) remote(ctx context.Context, url string) (refs, error) {
	out, err := g.run(ctx, "ls-remote", "--refs", url)
	if err != nil {
		return nil, err
	}
	result := refs{}
	for line := range strings.Lines(out) {
		oid, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok {
			return nil, errors.New("invalid remote ref")
		}
		if strings.HasPrefix(name, "refs/pull/") {
			name = "refs/backup/pr/" + strings.TrimPrefix(name, "refs/pull/")
		} else if !visibleRef(name) && !strings.HasPrefix(name, "refs/notes/") {
			continue
		}
		result[name] = oid
	}
	return result, nil
}
func visibleRef(name string) bool {
	return strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/")
}
func visible(r refs) refs {
	out := refs{}
	for name, oid := range r {
		if visibleRef(name) {
			out[name] = oid
		}
	}
	return out
}

var specs = []string{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*", "+refs/notes/*:refs/notes/*", "+refs/pull/*:refs/backup/pr/*"}

func (g git) fetch(ctx context.Context, url, dir, branch string) (refs, error) {
	if !exists(filepath.Join(dir, "HEAD")) {
		if err := g.do(ctx, "init", "--bare", dir); err != nil {
			return nil, err
		}
	}
	if err := g.do(ctx, "-C", dir, "config", "remote.origin.url", url); err != nil {
		return nil, err
	}
	for i, spec := range specs {
		action := "--add"
		if i == 0 {
			action = "--replace-all"
		}
		if err := g.do(ctx, "-C", dir, "config", action, "remote.origin.fetch", spec); err != nil {
			return nil, err
		}
	}
	// Retry a moving head once; never commit refs seen only before fetch.
	for range 2 {
		args := []string{"-C", dir, "fetch", "--force", "--prune", "--no-recurse-submodules", "origin"}
		if err := g.do(ctx, append(args, specs...)...); err != nil {
			return nil, err
		}
		local, err := g.local(ctx, dir)
		if err != nil {
			return nil, err
		}
		if branch != "" && local["refs/heads/"+branch] != "" {
			if err = g.do(ctx, "-C", dir, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
				return nil, err
			}
		}
		if err = g.do(ctx, "-C", dir, "fsck", "--full", "--no-dangling"); err != nil {
			return nil, err
		}
		remote, err := g.remote(ctx, url)
		if err != nil {
			return nil, err
		}
		if maps.Equal(local, remote) {
			return local, nil
		}
	}
	return nil, errors.New("source refs changed during collection")
}

var oidPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func lfsPath(dir, oid string) string {
	return filepath.Join(dir, "lfs", "objects", oid[:2], oid[2:4], oid)
}
func (g git) lfs(ctx context.Context, dir, url string) ([]string, error) {
	defer os.RemoveAll(filepath.Join(dir, "lfs", "incomplete"))
	defer os.RemoveAll(filepath.Join(dir, "lfs", "tmp"))
	out, err := g.run(ctx, "-C", dir, "lfs", "ls-files", "--all", "--json")
	if err != nil {
		return nil, err
	}
	var listing struct {
		Files []struct {
			OID  string
			Size *int64
		}
	}
	if err = json.Unmarshal([]byte(out), &listing); err != nil {
		return nil, errors.New("invalid LFS inventory")
	}
	objects := map[string]int64{}
	for _, obj := range listing.Files {
		if !oidPattern.MatchString(obj.OID) || obj.Size == nil || *obj.Size < 0 {
			return nil, errors.New("invalid LFS object")
		}
		objects[obj.OID] = max(objects[obj.OID], *obj.Size)
	}
	var missing int64
	for oid, size := range objects {
		if !exists(lfsPath(dir, oid)) {
			missing += size
		}
	}
	if err = core.EnsureSpace(g.c, missing, true); err != nil {
		return nil, err
	}
	if len(objects) > 0 {
		args := []string{"-C", dir}
		if strings.HasPrefix(url, "https://") {
			args = append(args, "-c", "lfs.url="+url+"/info/lfs")
		}
		if err = g.do(ctx, append(args, "lfs", "fetch", "--all", "origin")...); err != nil {
			return nil, err
		}
	}
	return g.verifyLFS(ctx, dir)
}
func (g git) verifyLFS(ctx context.Context, dir string) ([]string, error) {
	out, err := g.run(ctx, "-C", dir, "lfs", "ls-files", "--all", "--long")
	if err != nil {
		return nil, err
	}
	oids := map[string]bool{}
	for line := range strings.Lines(out) {
		oid, _, _ := strings.Cut(line, " ")
		if !oidPattern.MatchString(oid) {
			return nil, errors.New("invalid LFS ID")
		}
		if oids[oid] {
			continue
		}
		oids[oid] = true
		digest, err := core.SHA256(lfsPath(dir, oid))
		if err != nil || digest != oid {
			return nil, errors.New("missing or damaged LFS object")
		}
	}
	return append([]string{}, slices.Sorted(maps.Keys(oids))...), nil
}
func (g git) verify(ctx context.Context, root string, m manifest) error {
	if m.Refs == nil || m.LFS == nil {
		return errors.New("missing Git manifest fields")
	}
	for _, name := range []string{"repository.git", "wiki.git"} {
		want := m.Refs
		if name == "wiki.git" {
			want = m.WikiRefs
			if len(want) == 0 {
				continue
			}
		}
		dir := filepath.Join(root, name)
		if err := g.do(ctx, "-C", dir, "fsck", "--full", "--no-dangling"); err != nil {
			return err
		}
		actual, err := g.local(ctx, dir)
		if err != nil {
			return err
		}
		if !maps.Equal(want, actual) {
			return errors.New("Git refs differ from captured manifest")
		}
		oids, err := g.verifyLFS(ctx, dir)
		if err != nil {
			return err
		}
		if name == "repository.git" && !slices.Equal(oids, m.LFS) {
			return errors.New("Git LFS manifest mismatch")
		}
	}
	return nil
}
func (g git) pushBatch(ctx context.Context, dir, url, ref string, commits []string, previous string) error {
	tip := commits[len(commits)-1]
	err := g.do(ctx, "-C", dir, "push", "--force-with-lease="+ref+":"+previous, url, tip+":"+ref)
	if err == nil {
		return nil
	}
	remote, probeErr := g.remote(ctx, url)
	if probeErr != nil {
		return err
	}
	current := remote[ref]
	if current == tip {
		return nil
	}
	if i := slices.Index(commits, current); i >= 0 {
		return g.pushBatch(ctx, dir, url, ref, commits[i+1:], current)
	}
	if current != previous || len(commits) == 1 {
		return err
	}
	mid := len(commits) / 2
	if err = g.pushBatch(ctx, dir, url, ref, commits[:mid], previous); err != nil {
		return err
	}
	return g.pushBatch(ctx, dir, url, ref, commits[mid:], commits[mid-1])
}
func (g git) pushDefault(ctx context.Context, dir, url, branch string) error {
	ref := "refs/heads/" + branch
	size, err := core.TreeBytes(dir)
	if err != nil {
		return err
	}
	if size < 2<<30 {
		return g.do(ctx, "-C", dir, "push", url, "+"+ref+":"+ref)
	}
	result, err := g.run(ctx, "-C", dir, "rev-list", "--reverse", "--topo-order", ref)
	if err != nil {
		return err
	}
	commits := strings.Fields(result)
	remote, err := g.remote(ctx, url)
	if err != nil {
		return err
	}
	previous := remote[ref]
	commits = commits[slices.Index(commits, previous)+1:]
	for batch := range slices.Chunk(commits, 4) {
		if err = g.pushBatch(ctx, dir, url, ref, batch, previous); err != nil {
			return err
		}
		previous = batch[len(batch)-1]
	}
	return nil
}
