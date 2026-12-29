package github

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

var errUnsafe = errors.New("unsafe metadata path")

func checkPath(root, name string) error {
	if !fs.ValidPath(name) || name == "." {
		return errUnsafe
	}
	path := root
	for part := range strings.SplitSeq(name, "/") {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errUnsafe
		}
	}
	return nil
}
func verify(root string, sums map[string]string) error {
	if sums == nil {
		return errors.New("metadata inventory missing")
	}
	for name, digest := range sums {
		if err := checkPath(root, name); err != nil {
			return err
		}
		file := filepath.Join(root, name)
		if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
			return errUnsafe
		}
		actual, err := core.SHA256(file)
		if err != nil {
			return err
		}
		if actual != digest {
			return errors.New("metadata checksum mismatch")
		}
	}
	return nil
}
func VerifyChecksums(root string) error { return checkInventory(root, false) }

func VerifyCache(root string) error { return checkInventory(root, true) }

func checkInventory(root string, cache bool) error {
	if err := checkPath(root, "checksums.json"); err != nil {
		return err
	}
	var sums map[string]string
	if err := core.ReadJSON(filepath.Join(root, "checksums.json"), &sums); err != nil {
		return err
	}
	if cache {
		for rel, sha := range sums {
			if !core.ReleasePath(rel) {
				continue
			}
			if err := checkPath(root, rel); !os.IsNotExist(err) {
				continue
			}
			info := strings.TrimSuffix(rel, ".bin") + ".json"
			if err := checkPath(root, info); err != nil {
				return err
			}
			var saved struct{ SHA256 string }
			if err := core.ReadJSON(filepath.Join(root, info), &saved); err != nil {
				return err
			}
			if len(sha) != 64 || sha != saved.SHA256 || sums[info] == "" {
				return errors.New("invalid release cache reference")
			}
			delete(sums, rel)
		}
	}
	return verify(root, sums)
}
func ValidateMetadata(root string) (map[string]string, error) {
	sums := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !d.Type().IsRegular() || strings.HasSuffix(name, ".temp") || strings.HasSuffix(name, ".partial") || strings.HasPrefix(name, ".write-") {
			return errUnsafe
		}
		if strings.HasSuffix(name, ".json") {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Size() > 64<<20 {
				return errors.New("oversized metadata JSON")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !json.Valid(data) {
				return errors.New("invalid metadata JSON")
			}
			if name == "manifest.json" {
				if err := checkManifest(filepath.Dir(path), data); err != nil {
					return err
				}
			}
		}
		if name != "checksums.json" {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			sums[rel], err = core.SHA256(path)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for rel := range sums {
		bin := strings.TrimSuffix(rel, ".json") + ".bin"
		if !strings.HasSuffix(rel, ".json") || !core.ReleasePath(bin) {
			continue
		}
		var saved struct{ SHA256 string }
		if err := core.ReadJSON(filepath.Join(root, rel), &saved); err != nil {
			return nil, err
		}
		if len(saved.SHA256) != 64 || sums[bin] != "" && sums[bin] != saved.SHA256 {
			return nil, errors.New("release checksum mismatch")
		}
		sums[bin] = saved.SHA256
	}
	return sums, core.WriteJSON(filepath.Join(root, "checksums.json"), sums)
}
func checkManifest(dir string, data []byte) error {
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	for _, a := range m.Attachments {
		if !a.Success || a.Name == "" || a.Name != filepath.Base(a.Name) {
			return errors.New("missing or unsafe attachment")
		}
		info, err := os.Lstat(filepath.Join(dir, a.Name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || a.Size != nil && info.Size() != *a.Size {
			return errors.New("attachment invalid or incomplete")
		}
	}
	return nil
}

// Complete a rename interrupted in the previous exporter before checking its manifests.
func RecoverRename(root string) error {
	var intent struct {
		Old, New    string
		Inventories map[string]map[string]string
	}
	journal := filepath.Join(root, "metadata-rename.json")
	if err := core.ReadJSON(journal, &intent); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !valid(intent.Old) || !valid(intent.New) {
		return errUnsafe
	}
	const repos = "export/repositories/"
	if err := checkPath(root, repos+intent.Old); err == nil {
		if err := os.Rename(filepath.Join(root, repos, intent.Old), filepath.Join(root, repos, intent.New)); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := checkPath(root, repos+intent.New); err != nil {
		return err
	}
	if err := core.SyncDir(filepath.Join(root, repos)); err != nil {
		return err
	}
	for name, sums := range intent.Inventories {
		if name != "checksums.json" && name != "export/checksums.json" {
			return errUnsafe
		}
		path := filepath.Join(root, name)
		if err := verify(filepath.Dir(path), sums); err != nil {
			return err
		}
		if err := core.WriteJSON(path, sums); err != nil {
			return err
		}
	}
	if err := os.Remove(journal); err != nil {
		return err
	}
	return core.SyncDir(root)
}
