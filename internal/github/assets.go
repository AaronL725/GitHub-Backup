package github

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

// An empty local path probes Drive. A nonempty path uploads and verifies one file.
type ReleaseSink func(ctx context.Context, rel, local, digest string, size int64) (bool, error)

func CompactReleaseCache(ctx context.Context, root string, sink ReleaseSink) error {
	var sums map[string]string
	if err := core.ReadJSON(filepath.Join(root, "checksums.json"), &sums); err != nil {
		return err
	}
	for rel, digest := range sums {
		if !core.ReleasePath(rel) {
			continue
		}
		sidecar := strings.TrimSuffix(rel, ".bin") + ".json"
		if sums[sidecar] == "" {
			continue
		}
		path := filepath.Join(root, rel)
		file, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		var saved struct{ SHA256 string }
		if err = core.ReadJSON(filepath.Join(root, sidecar), &saved); err != nil {
			return err
		}
		if saved.SHA256 != digest {
			return errors.New("release checksum mismatch")
		}
		matched, err := sink(ctx, rel, "", digest, file.Size())
		if err != nil {
			return err
		}
		if matched {
			if err = os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Client) releases(ctx context.Context, base, root string, sink ReleaseSink) error {
	// The controller verified this inventory under the backup lock before linking the baseline.
	var verified map[string]string
	if err := core.ReadJSON(filepath.Join(filepath.Dir(root), "checksums.json"), &verified); err != nil && !os.IsNotExist(err) {
		return err
	}
	ids := []int64{}
	assets := []object{}
	err := c.each(ctx, base+"/releases", func(releases []object) error {
		for _, r := range releases {
			id, err := positive(r["id"])
			if err != nil {
				return err
			}
			ids = append(ids, id)
			dir := strconv.FormatInt(id, 10)
			if err := core.WriteJSON(filepath.Join(root, dir, "release.json"), r); err != nil {
				return err
			}
			err = c.each(ctx, base+"/releases/"+dir+"/assets", func(page []object) error {
				for _, a := range page {
					aid, err := positive(a["id"])
					if err != nil {
						return err
					}
					name := strconv.FormatInt(aid, 10)
					rel := filepath.Join(dir, name+".bin")
					key := filepath.Join("releases", rel)
					addr := api + base + "/releases/assets/" + name
					path := filepath.Join(root, rel)
					if sink != nil {
						err = c.storeRelease(ctx, sink, key, addr, path, a, verified[key])
					} else {
						err = c.asset(ctx, addr, path, a, verified[key])
					}
					if err != nil {
						return err
					}
					assets = append(assets, object{"release_id": id, "asset_id": aid, "original_name": a["name"], "path": rel})
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return core.WriteJSON(filepath.Join(root, "inventory.json"), object{"release_ids": ids, "assets": assets})
}
func (c *Client) storeRelease(ctx context.Context, sink ReleaseSink, rel, addr, path string, a object, verified string) error {
	size, err := strconv.ParseInt(fmt.Sprint(a["size"]), 10, 64)
	if err != nil || size < 0 {
		return errors.New("invalid release asset size")
	}
	digest := strings.TrimPrefix(asString(a["digest"]), "sha256:")
	info := strings.TrimSuffix(path, ".bin") + ".json"
	identity := object{"id": a["id"], "name": a["name"], "size": size, "updated_at": a["updated_at"], "digest": a["digest"]}
	if digest == "" && verified != "" {
		var prev struct {
			Identity object
			SHA256   string
		}
		if err = core.ReadJSON(info, &prev); err != nil {
			return err
		}
		if prev.SHA256 == verified && fmt.Sprint(prev.Identity["id"]) == fmt.Sprint(a["id"]) && prev.Identity["updated_at"] == a["updated_at"] && prev.Identity["name"] == a["name"] && fmt.Sprint(prev.Identity["size"]) == fmt.Sprint(size) {
			digest = verified
		}
	}
	ok, err := sink(ctx, rel, "", digest, size)
	if err != nil {
		return err
	}
	if !ok {
		if err = c.asset(ctx, addr, path, a, verified); err != nil {
			return err
		}
		var saved struct{ SHA256 string }
		if err = core.ReadJSON(info, &saved); err != nil {
			return err
		}
		digest = saved.SHA256
		ok, err = sink(ctx, rel, path, digest, size)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("unverified release upload")
		}
	}
	if err = core.WriteJSON(info, object{"identity": identity, "sha256": digest}); err != nil {
		return err
	}
	if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (c *Client) asset(ctx context.Context, addr, path string, a object, verifiedSum string) error {
	info := strings.TrimSuffix(path, ".bin") + ".json"
	size, err := strconv.ParseInt(fmt.Sprint(a["size"]), 10, 64)
	if err != nil || size < 0 {
		return errors.New("invalid release asset size")
	}
	identity := object{"id": a["id"], "name": a["name"], "size": size, "updated_at": a["updated_at"], "digest": a["digest"]}
	var old struct {
		Identity object
		SHA256   string
	}
	if err := core.ReadJSON(info, &old); err != nil && !os.IsNotExist(err) {
		return err
	}
	same := true
	for k, v := range identity {
		if fmt.Sprint(v) != fmt.Sprint(old.Identity[k]) {
			same = false
			break
		}
	}
	digest := strings.TrimPrefix(asString(a["digest"]), "sha256:")
	if same && (digest == "" || digest == old.SHA256) {
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.Size() == size {
			if verifiedSum != "" && verifiedSum == old.SHA256 {
				return nil
			}
			if sum, err := core.SHA256(path); err == nil && sum == old.SHA256 {
				return nil
			}
		}
	}
	_, sum, err := c.download(ctx, addr, path, size, digest)
	if err != nil {
		return err
	}
	return core.WriteJSON(info, object{"identity": identity, "sha256": sum})
}
func (c *Client) download(ctx context.Context, addr, path string, size int64, digest string) (int64, string, error) {
	if err := core.EnsureSpace(c.cfg, max(0, size), true); err != nil {
		return 0, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(60, c.cfg.CommandTimeoutSeconds))*time.Second)
	defer cancel()
	resp, err := c.request(ctx, "GET", addr, nil, "application/octet-stream")
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if size >= 0 && resp.ContentLength >= 0 && size != resp.ContentLength {
		return 0, "", errors.New("asset content length mismatch")
	}
	if size < 0 {
		size = resp.ContentLength
		if size >= 0 {
			if err := core.EnsureSpace(c.cfg, size, true); err != nil {
				return 0, "", err
			}
		}
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") && resp.Request != nil && resp.Request.URL.Host == "github.com" {
		return 0, "", errors.New("attachment requires authentication")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return 0, "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".write-")
	if err != nil {
		return 0, "", err
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	w := io.MultiWriter(f, h)
	var n int64
	buf := make([]byte, 128<<10)
	// One bounded chunk per disk reserve check, including unknown-length attachments.
	for {
		block := int64(4 << 20)
		if size >= 0 {
			block = min(block, size-n+1)
		}
		if err = core.EnsureSpace(c.cfg, block, true); err != nil {
			break
		}
		var count int64
		count, err = io.CopyBuffer(w, io.LimitReader(resp.Body, block), buf)
		if err == nil && count < block {
			err = io.EOF
		}
		n += count
		if err == io.EOF {
			err = nil
			break
		}
		if err != nil || size >= 0 && n > size {
			break
		}
	}
	if err == nil && (size < 0 || size == n) {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return 0, "", err
	}
	sum := fmt.Sprintf("%x", h.Sum(nil))
	if size >= 0 && size != n || digest != "" && !strings.EqualFold(digest, sum) {
		return 0, "", errors.New("download size or digest mismatch")
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return 0, "", err
	}
	return n, sum, core.SyncDir(filepath.Dir(path))
}
