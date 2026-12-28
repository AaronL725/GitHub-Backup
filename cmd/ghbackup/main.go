package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/archive"
	"github.com/AaronL725/GitHub-Backup/internal/backup"
	"github.com/AaronL725/GitHub-Backup/internal/bot"
	"github.com/AaronL725/GitHub-Backup/internal/core"
)

var unhealthy = errors.New("incomplete backup")

func main() {
	syscall.Umask(0077)
	if len(os.Args) > 1 && os.Args[1] == "credential" {
		if len(os.Args) == 3 && os.Args[2] == "get" {
			backup.Credential(os.Stdin, os.Stdout)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil && !errors.Is(err, context.Canceled) {
		if !errors.Is(err, unhealthy) {
			json.NewEncoder(os.Stderr).Encode(map[string]any{"ok": false, "error": err.Error()})
		}
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	global := flag.NewFlagSet("ghbackup", flag.ContinueOnError)
	path := global.String("config", "/run/secrets/ghbackup.toml", "private TOML config")
	wait := global.Bool("wait-lock", false, "wait for current task")
	if err := global.Parse(args); err != nil {
		return err
	}
	name := global.Arg(0)
	if name == "" {
		return errors.New("expected scheduler, telegram, doctor, status, inventory, init-archive, sync, cleanup, snapshots, verify, drill or restore")
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	task := job{name: name}
	switch name {
	case "sync":
		flags.StringVar(&task.kind, "kind", "all", "git, metadata or all")
		flags.BoolVar(&task.full, "full", false, "full metadata refresh")
	case "status":
		flags.IntVar(&task.age, "max-age", 0, "maximum seconds since check")
	case "restore":
		flags.StringVar(&task.target, "target", "", "new directory")
		flags.StringVar(&task.category, "category", "", "git or metadata")
		flags.StringVar(&task.point, "snapshot", "latest", "restore point")
		fallthrough
	case "verify", "drill", "snapshots":
		flags.StringVar(&task.rid, "repo-id", "", "source repository ID")
	case "health":
		flags.StringVar(&task.kind, "service", "scheduler", "scheduler or bot")
	case "scheduler", "telegram", "doctor", "inventory", "init-archive", "cleanup", "storage-limit":
	default:
		return errors.New("unknown command")
	}
	if err := flags.Parse(global.Args()[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	c, err := core.Load(*path)
	if err != nil {
		return err
	}
	if name == "storage-limit" {
		fmt.Println(c.LocalStorageLimitBytes)
		return nil
	}
	if err = c.ValidateStorage(); err != nil {
		return err
	}
	switch name {
	case "scheduler":
		return serve(ctx, c)
	case "telegram":
		return bot.Serve(ctx, c)
	case "health":
		if task.kind != "bot" && task.kind != "scheduler" {
			return errors.New("unknown service")
		}
		info, e := os.Stat(filepath.Join(c.DataDir, task.kind+"-health.json"))
		if e != nil || time.Since(info.ModTime()) > 120*time.Second {
			return errors.New("stale heartbeat")
		}
		return nil
	case "status":
		report, ok, e := backup.Status(c, time.Duration(task.age)*time.Second)
		if e != nil {
			return e
		}
		if e = output(report); e != nil {
			return e
		}
		if !ok {
			return unhealthy
		}
		return nil
	case "doctor":
		return doctor(ctx, c)
	case "inventory":
		data, e := backup.Inventory(ctx, c)
		if e != nil {
			return e
		}
		return output(data)
	}
	return task.execute(ctx, c, *wait)
}
func output(data any) error { return json.NewEncoder(os.Stdout).Encode(data) }
func doctor(ctx context.Context, c core.Config) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	versions := map[string]string{"go": runtime.Version()}
	for _, args := range [][]string{{"git", "--version"}, {"git-lfs", "version"}, {"rclone", "version"}} {
		out, err := core.Command(ctx, args[0], args[1:]...).Output()
		if err != nil {
			return fmt.Errorf("%s unavailable", args[0])
		}
		versions[args[0]] = strings.SplitN(string(out), "\n", 2)[0]
	}
	if c.SourceToken == "" || c.DestinationToken == "" || c.DriveClientID == "" || c.DriveClientSecret == "" || c.DriveRefreshToken == "" {
		return errors.New("backup credentials missing")
	}
	disk, err := core.Usage(c.DataDir)
	if err != nil {
		return err
	}
	return output(map[string]any{"versions": versions, "storage": disk, "coverage_exclusions": backup.Exclusions})
}

type job struct {
	name, kind, category, rid, point, target string
	full                                     bool
	age                                      int
}

func (j job) execute(ctx context.Context, c core.Config, wait bool) error {
	lock, err := core.Lock(ctx, filepath.Join(c.DataDir, ".controller.lock"), wait)
	if err != nil {
		return err
	}
	defer lock.Close()
	if j.name == "init-archive" {
		return archive.New(c).Init(ctx)
	}
	if j.name == "snapshots" {
		rows, err := archive.New(c).Snapshots(ctx, j.rid)
		if err != nil {
			return err
		}
		return output(rows)
	}
	if err = core.Cleanup(c); err != nil {
		return err
	}
	var report *backup.Report
	switch j.name {
	case "cleanup":
		return nil
	case "sync":
		report, err = backup.Sync(ctx, c, j.kind, j.full)
	case "verify", "drill":
		report, err = backup.Verify(ctx, c, j.name, j.rid)
	case "restore":
		snapshot, e := backup.Restore(ctx, c, j.rid, j.target, j.point, j.category)
		if e != nil {
			return e
		}
		return output(map[string]any{"snapshot": snapshot, "target": j.target, "verified": true})
	default:
		return errors.New("unknown job")
	}
	if err != nil {
		return err
	}
	if err = output(report); err != nil {
		return err
	}
	if len(report.Errors) > 0 {
		return unhealthy
	}
	return nil
}
