package archive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

// Drive reports both digests without downloading the release payloads.
func (a *Archive) releaseFiles(ctx context.Context, current string) (map[string]fileInfo, error) {
	var rows []struct {
		Path   string
		Size   int64
		Hashes struct{ SHA256, MD5 string }
	}
	err := a.decode(ctx, &rows, "lsjson", current+"/releases", "-R", "--files-only", "--include=*.bin", "--hash", "--hash-type=SHA256", "--hash-type=MD5")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	files := make(map[string]fileInfo, len(rows))
	for _, row := range rows {
		rel := "releases/" + row.Path
		if !core.ReleasePath(rel) {
			continue
		}
		if _, duplicate := files[rel]; duplicate {
			return nil, errors.New("ambiguous Drive release asset")
		}
		files[rel] = fileInfo{SHA: row.Hashes.SHA256, MD5: row.Hashes.MD5, Size: row.Size, Original: "metadata/" + rel}
	}
	return files, nil
}

// A failed export can leave verified assets in place. Only the final index publishes a snapshot.
func (a *Archive) ReleaseSink(rid, name string) func(context.Context, string, string, string, int64) (bool, error) {
	var known map[string]fileInfo
	var current, history string
	return func(ctx context.Context, rel, local, digest string, size int64) (bool, error) {
		if !validRepo.MatchString(rid) || !safePath(name) || strings.Contains(name, "/") || !core.ReleasePath(rel) || size < 0 {
			return false, errInvalid
		}
		if known == nil {
			tmp, err := os.MkdirTemp(a.c.DataDir, ".plain-")
			if err != nil {
				return false, err
			}
			defer os.RemoveAll(tmp)
			folder, err := a.folder(ctx, tmp, rid, name)
			if err != nil {
				return false, err
			}
			var nonce [8]byte
			rand.Read(nonce[:])
			current = a.remote + folder + "/元数据"
			history = a.remote + folder + "/历史/" + time.Now().Format("2006-01-02/150405") + "-assets-" + hex.EncodeToString(nonce[:]) + "/元数据"
			known, err = a.releaseFiles(ctx, current)
			if err != nil {
				return false, err
			}
		}
		if f, ok := known[rel]; ok && f.Size == size && len(digest) == 64 && f.SHA == digest {
			return true, nil
		}
		if local == "" {
			return false, nil
		}
		if len(digest) != 64 || !core.Within(a.c.DataDir, local) {
			return false, errInvalid
		}
		if err := a.run(ctx, nil, "copyto", local, current+"/"+rel, "--checksum", "--no-update-modtime", "--backup-dir", history+"/"+filepath.Dir(rel)); err != nil {
			return false, err
		}
		var got struct {
			Size   int64
			Hashes struct{ SHA256 string }
		}
		if err := a.decode(ctx, &got, "lsjson", current+"/"+rel, "--stat", "--hash", "--hash-type=SHA256"); err != nil {
			return false, err
		}
		if got.Size != size || got.Hashes.SHA256 != digest {
			return false, errors.New("Drive release checksum mismatch")
		}
		known[rel] = fileInfo{SHA: digest, Size: size}
		return true, nil
	}
}

func (a *Archive) addRemoteReleases(ctx context.Context, source, current string, m *manifest) error {
	var sums map[string]string
	if err := core.ReadJSON(filepath.Join(source, "metadata/checksums.json"), &sums); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var remote map[string]fileInfo
	for rel, sha := range sums {
		if !core.ReleasePath(rel) {
			continue
		}
		key := "元数据/" + rel
		if f, ok := m.Files[key]; ok && f.SHA != sha {
			return errors.New("local release checksum mismatch")
		}
		if remote == nil {
			var err error
			remote, err = a.releaseFiles(ctx, current)
			if err != nil {
				return err
			}
		}
		f, ok := remote[rel]
		if !ok || len(f.MD5) != 32 || len(sha) != 64 || f.SHA != sha || f.Size < 0 {
			return errors.New("missing or corrupt Drive release asset")
		}
		m.Files[key] = f
	}
	return nil
}
