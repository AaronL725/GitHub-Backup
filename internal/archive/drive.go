package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

const format = "ghbackup-plain-files-v1"
const system = "_系统/"

var (
	ErrFull        = errors.New("Google Drive storage quota exceeded; uploads deferred")
	ErrUnavailable = errors.New("Drive service, quota or authorization unavailable")
)

type Archive struct {
	c      core.Config
	remote string
}

func New(c core.Config) *Archive {
	return &Archive{c: c, remote: strings.TrimRight(c.DriveRepository, "/") + "/"}
}

// Keep provider diagnostics out of logs and bound the error buffer on long transfers.
type diagnostic []byte

func (d *diagnostic) Write(p []byte) (int, error) {
	const limit = 16384
	if len(p) >= limit {
		*d = append((*d)[:0], p[len(p)-limit:]...)
	} else {
		if excess := len(*d) + len(p) - limit; excess > 0 {
			*d = (*d)[excess:]
		}
		*d = append(*d, p...)
	}
	return len(p), nil
}

func classify(op string, code int, detail string) error {
	detail = strings.ToLower(detail)
	_, api, _ := strings.Cut(detail, "googleapi: error")
	switch {
	case strings.Contains(api, "storagequotaexceeded"), strings.Contains(api, "drive storage quota has been exceeded"):
		return ErrFull
	case strings.Contains(api, "ratelimitexceeded"), strings.Contains(api, "dailylimitexceeded"), strings.Contains(api, "unauthorized"), strings.Contains(detail, "invalid_grant"), strings.Contains(api, "429:"), strings.Contains(api, "503:"), strings.Contains(api, "502:"), strings.Contains(detail, "connection reset"), strings.Contains(detail, "context deadline exceeded"):
		return ErrUnavailable
	case strings.Contains(detail, "no space left on device"):
		return fmt.Errorf("Drive operation failed: %w", core.ErrSpace)
	case strings.Contains(detail, "cannotdownloadabusivefile"):
		return errors.New("Google blocked an archive download")
	case code == 3 || code == 4:
		return os.ErrNotExist
	}
	return fmt.Errorf("Drive %s failed (rclone exit %d)", op, code)
}

func (a *Archive) run(ctx context.Context, stdout io.Writer, args ...string) error {
	if a.c.CommandTimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(a.c.CommandTimeoutSeconds)*time.Second)
		defer cancel()
	}
	config := os.DevNull
	if a.c.DriveClientID != "" {
		var err error
		config, err = a.c.RcloneConfig()
		if err != nil {
			return err
		}
	}
	args = append(args, "--config", config, "--cache-dir", filepath.Join(a.c.DataDir, ".cache/rclone"), "--transfers=2", "--checkers=4", "--buffer-size=1M", "--multi-thread-streams=0", "--max-backlog=512", "--stats=0", "--tpslimit=8")
	cmd := core.Command(ctx, "rclone", args...)
	var detail diagnostic
	cmd.Stdout = stdout
	cmd.Stderr = &detail
	err := cmd.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
	if e, ok := err.(*exec.ExitError); ok {
		return classify(args[0], e.ExitCode(), string(detail))
	}
	return err
}

func (a *Archive) decode(ctx context.Context, out any, args ...string) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() { err := a.run(ctx, w, args...); w.CloseWithError(err); done <- err }()
	dec := json.NewDecoder(r)
	err := dec.Decode(out)
	if err == nil && dec.Decode(new(any)) != io.EOF {
		err = errors.New("invalid Drive JSON")
	}
	r.Close()
	if runErr := <-done; runErr != nil {
		return runErr
	}
	return err
}

func (a *Archive) read(ctx context.Context, rel string, out any) error {
	return a.decode(ctx, out, "cat", a.remote+rel)
}

func (a *Archive) put(ctx context.Context, dir, rel string, v any) error {
	p := filepath.Join(dir, "upload.json")
	if err := core.WriteJSON(p, v); err != nil {
		return err
	}
	return a.run(ctx, nil, "copyto", p, a.remote+rel, "--checksum")
}

func (a *Archive) Available(ctx context.Context) error {
	var marker struct{ Format string }
	if err := a.read(ctx, system+"format.json", &marker); err != nil {
		return err
	}
	if marker.Format != format {
		return errors.New("plain Drive archive is not initialized")
	}
	return nil
}

func (a *Archive) CheckCapacity(ctx context.Context) error {
	if a.c.DriveClientID == "" {
		return nil
	}
	var usage struct{ Free *int64 }
	if err := a.decode(ctx, &usage, "about", a.remote, "--json"); err != nil {
		return err
	}
	if usage.Free != nil && *usage.Free <= 0 {
		return ErrFull
	}
	return nil
}

func (a *Archive) Init(ctx context.Context) error {
	var list []json.RawMessage
	if err := a.decode(ctx, &list, "lsjson", a.remote, "--max-depth=1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(list) != 0 {
		return errors.New("Drive destination is not empty")
	}
	tmp, err := os.MkdirTemp(a.c.DataDir, ".plain-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = a.put(ctx, tmp, system+"repos.json", map[string]string{}); err != nil {
		return err
	}
	if err = a.put(ctx, tmp, system+"index-version.json", map[string]int{"version": 2}); err != nil {
		return err
	}
	return a.put(ctx, tmp, system+"format.json", map[string]any{"format": format, "encrypted": false})
}
