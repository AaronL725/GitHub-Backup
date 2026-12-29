package main

import (
	"context"
	"errors"
	"github.com/AaronL725/GitHub-Backup/internal/backup"
	"github.com/AaronL725/GitHub-Backup/internal/core"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Coalesce missed ticks by task, keeping the order of the first due time.
type schedule []string

func (q *schedule) due(t time.Time) {
	add := func(name string) {
		if !slices.Contains(*q, name) {
			*q = append(*q, name)
		}
	}
	if t.Minute()%5 == 0 {
		add("git")
	}
	if t.Minute()%15 == 2 {
		add("metadata")
	}
	if t.Minute() == 9 {
		add("cleanup")
	}
	if t.Weekday() == time.Sunday && t.Hour() == 4 && t.Minute() == 17 {
		add("verify")
	}
	if t.Day() == 1 && t.Hour() == 5 && t.Minute() == 17 {
		add("drill")
	}
}
func serve(ctx context.Context, c core.Config) error {
	zone, err := time.LoadLocation(c.TelegramTimezone)
	if err != nil {
		return err
	}
	lock, err := core.Lock(ctx, filepath.Join(c.DataDir, ".scheduler.lock"), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err := backup.ReadState(c.DataDir)
	if err != nil {
		return err
	}
	var queue schedule
	if state.Initial() {
		queue = append(queue, "all")
	}
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	next := time.Now().In(zone).Truncate(time.Minute)
	var running string
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		if running != "" {
			<-done
		}
	}()
	for {
		now := time.Now().In(zone)
		if now.Sub(next) > 24*time.Hour {
			next = now.Add(-24 * time.Hour).Truncate(time.Minute)
		}
		for !next.After(now) {
			queue.due(next)
			next = next.Add(time.Minute)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if running == "" && len(queue) > 0 {
			running, queue = queue[0], queue[1:]
			task := job{name: running}
			if running == "git" || running == "metadata" || running == "all" {
				task = job{name: "sync", kind: running, full: running == "all"}
			}
			output(map[string]any{"at": core.Now(), "task": running, "status": "starting"})
			go func() { done <- task.execute(ctx, c, true) }()
		}
		if err = core.WriteJSON(filepath.Join(c.DataDir, "scheduler-health.json"), map[string]any{"at": core.Now(), "task": running, "queued": queue, "pid": os.Getpid()}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case err := <-done:
			result := map[string]any{"at": core.Now(), "task": running, "exit_code": 0}
			if err != nil {
				result["exit_code"] = 1
				if !errors.Is(err, unhealthy) {
					result["error"] = err.Error()
				}
			}
			output(result)
			running = ""
		}
	}
}
