package core

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type Disk struct {
	Total int64 `json:"total_bytes"`
	Used  int64 `json:"used_bytes"`
	Free  int64 `json:"free_bytes"`
}

func Usage(path string) (Disk, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return Disk{}, err
	}
	b := int64(s.Bsize)
	return Disk{int64(s.Blocks) * b, int64(s.Blocks-s.Bfree) * b, int64(s.Bavail) * b}, nil
}
func (c Config) ValidateStorage() error {
	if c.LocalStorageLimitBytes == 0 {
		return os.MkdirAll(c.DataDir, 0700)
	}
	var dev uint64
	for i, path := range []string{c.DataDir, "/restore"} {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		d, err := Usage(path)
		if err != nil {
			return err
		}
		current := uint64(info.Sys().(*syscall.Stat_t).Dev)
		if !info.IsDir() || d.Total > c.LocalStorageLimitBytes || i > 0 && current != dev {
			return errors.New("bounded work and restore volume missing")
		}
		dev = current
	}
	return nil
}

var ErrSpace = errors.New("local storage reserve reached, pending backups retained")

func EnsureSpace(c Config, additional int64, reserve bool) error {
	d, err := Usage(c.DataDir)
	if err != nil {
		return err
	}
	if reserve {
		d.Free -= c.MinimumFreeBytes
	}
	if additional < 0 || d.Free < additional {
		return ErrSpace
	}
	return nil
}
func TreeBytes(root string) (int64, error) {
	var total int64
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Sys().(*syscall.Stat_t).Blocks * 512
		}
		return nil
	})
	return total, err
}
func Cleanup(c Config) error {
	removed := 0
	patterns := []string{".plain-*", ".hydrate-*", "ghbackup-drill-*", "drive-queue/.building-*", "repos/*/.metadata-baseline-building"}
	for _, base := range []string{"repos/*/git/", "drive-queue/*/repos/*/git/"} {
		patterns = append(patterns, base+"*/lfs/incomplete", base+"*/lfs/tmp")
	}
	for _, pattern := range patterns {
		items, err := filepath.Glob(filepath.Join(c.DataDir, pattern))
		if err != nil {
			return err
		}
		for _, p := range items {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return err
			}
			if resolved != p {
				continue
			}
			if err = os.RemoveAll(p); err != nil {
				return err
			}
			removed++
		}
	}
	if c.LocalStorageLimitBytes > 0 {
		entries, err := os.ReadDir("/restore")
		if err != nil {
			return err
		}
		cutoff := time.Now().Add(-time.Duration(c.RestoreRetentionHours) * time.Hour)
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.ModTime().Before(cutoff) {
				if err = os.RemoveAll(filepath.Join("/restore", entry.Name())); err != nil {
					return err
				}
				removed++
			}
		}
	}
	return WriteJSON(filepath.Join(c.DataDir, "cleanup.json"), map[string]any{"at": Now(), "removed": removed})
}
