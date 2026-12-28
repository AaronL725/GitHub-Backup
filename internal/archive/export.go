package archive

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

var pointer = regexp.MustCompile(`^version https://git-lfs.github.com/spec/v1\noid sha256:([0-9a-f]{64})\nsize ([0-9]+)\n?$`)

// git cat-file returns committed bytes without running filters or checking out symlinks.
func (m *manifest) export(ctx context.Context, c core.Config, repo, branch, out string) error {
	if branch == "" {
		*m.Code = true
		return nil
	}
	if c.CommandTimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(c.CommandTimeoutSeconds)*time.Second)
		defer cancel()
	}
	ref := "refs/heads/" + branch
	if err := core.Command(ctx, "git", "-C", repo, "show-ref", "--verify", "--quiet", ref).Run(); err != nil {
		if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 1 {
			*m.Code = true
			return nil
		}
		return err
	}
	err := m.exportTree(ctx, c, repo, ref, out)
	if errors.Is(err, core.ErrSpace) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		for key := range m.Files {
			if strings.HasPrefix(key, "代码/") {
				delete(m.Files, key)
			}
		}
		return os.RemoveAll(out)
	}
	*m.Code = err == nil
	return err
}

func (m *manifest) exportTree(ctx context.Context, c core.Config, repo, ref, out string) error {
	listing := core.Command(ctx, "git", "-C", repo, "ls-tree", "-rlz", "--full-tree", ref)
	tree, err := listing.StdoutPipe()
	if err != nil {
		return err
	}
	blobs := core.Command(ctx, "git", "-C", repo, "cat-file", "--batch")
	request, err := blobs.StdinPipe()
	if err != nil {
		return err
	}
	data, err := blobs.StdoutPipe()
	if err != nil {
		return err
	}
	if err = listing.Start(); err != nil {
		return err
	}
	defer func() {
		if listing.ProcessState == nil {
			listing.Process.Kill()
			listing.Wait()
		}
	}()
	if err = blobs.Start(); err != nil {
		return err
	}
	defer func() {
		if blobs.ProcessState == nil {
			blobs.Process.Kill()
			blobs.Wait()
		}
	}()
	names, reader := bufio.NewReader(tree), bufio.NewReader(data)
	var budget int64
	for {
		line, err := names.ReadString(0)
		if err == io.EOF && line == "" {
			break
		}
		if err != nil {
			return err
		}
		header, name, ok := strings.Cut(strings.TrimSuffix(line, "\x00"), "\t")
		fields := strings.Fields(header)
		if !ok || !safePath(name) || len(fields) != 4 {
			return errInvalid
		}
		mode, kind, oid := fields[0], fields[1], fields[2]
		if kind == "commit" {
			name += ".submodule.txt"
		} else if mode == "120000" {
			name += ".symlink.txt"
		}
		path := filepath.Join(out, name)
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if kind == "commit" {
			size = 128
		} else if err != nil || size < 0 || kind != "blob" {
			return errInvalid
		}
		// Reserve space in chunks so large trees don't require an in-memory inventory.
		if budget < size+4096 {
			if err = core.EnsureSpace(c, size+(16<<20), true); err != nil {
				return err
			}
			budget = size + (16 << 20)
		}
		budget -= size + 4096
		if kind == "commit" {
			text := "Submodule commit: " + oid + "\n"
			err = writeBlob(path, strings.NewReader(text), int64(len(text)))
		} else {
			if _, err = fmt.Fprintln(request, oid); err != nil {
				return err
			}
			h, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			if h != oid+" blob "+fields[3]+"\n" {
				return errors.New("invalid git blob header")
			}
			if size < 1024 && mode != "120000" {
				err = smallBlob(repo, path, reader, size)
			} else {
				err = writeBlob(path, reader, size)
			}
			if err != nil {
				return err
			}
			if end, err := reader.ReadByte(); err != nil || end != '\n' {
				return errors.New("truncated git blob")
			}
		}
		if err != nil {
			return err
		}
		if err = m.add(ctx, path, "代码/"+name, "git/code/"+name); err != nil {
			return err
		}
	}
	request.Close()
	if err = listing.Wait(); err != nil {
		return err
	}
	return blobs.Wait()
}

func writeBlob(path string, r io.Reader, n int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.CopyN(f, r, n)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func smallBlob(repo, path string, r io.Reader, n int64) error {
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	match := pointer.FindSubmatch(b)
	if match == nil {
		return writeBlob(path, bytes.NewReader(b), n)
	}
	oid := string(match[1])
	src := filepath.Join(repo, "lfs/objects", oid[:2], oid[2:4], oid)
	stat, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() || strconv.FormatInt(stat.Size(), 10) != string(match[2]) {
		return errors.New("invalid LFS object")
	}
	return os.Link(src, path)
}
