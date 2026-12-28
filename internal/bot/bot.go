package bot

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type bot struct {
	c        core.Config
	db       *store
	client   *http.Client
	endpoint string
	zone     *time.Location
	unsaved  map[string]incident
}

// Serve runs a single private polling session and at most one backup child.
func Serve(ctx context.Context, c core.Config) error {
	if c.TelegramUserID <= 0 || !regexp.MustCompile(`^[0-9]{5,}:[A-Za-z0-9_-]{20,}$`).MatchString(c.TelegramToken) {
		return errors.New("invalid Telegram credentials")
	}
	zone, err := time.LoadLocation(c.TelegramTimezone)
	if err != nil {
		return errors.New("invalid Telegram time zone")
	}
	db, err := openStore(c.DataDir)
	if err != nil {
		return err
	}
	defer db.Close()
	lock, err := core.Lock(ctx, filepath.Join(c.DataDir, ".telegram.lock"), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = db.interrupted(); err != nil {
		return err
	}
	client := &http.Client{Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	b := &bot{c: c, db: db, client: client, endpoint: "https://api.telegram.org/bot" + c.TelegramToken + "/", zone: zone}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { b.worker(ctx) })
	wg.Go(func() { b.watch(ctx) })
	err = b.poll(ctx)
	cancel()
	wg.Wait()
	return err
}
func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
func (b *bot) poll(ctx context.Context) error {
	var offset int64
	if err := b.db.get("telegram_offset", &offset); err != nil {
		return err
	}
	var last int64
	if err := b.db.get("telegram_last", &last); err != nil {
		return err
	}
	var retryMenu time.Time
	registered := false
	delay := time.Second
	for ctx.Err() == nil {
		if !registered && time.Now().After(retryMenu) {
			retryMenu = time.Now().Add(10 * time.Minute)
			if err := b.register(ctx); err == nil {
				registered = true
			}
		}
		// After one idle week Telegram may resume with a lower, random update ID.
		if time.Now().Unix()-last > 6*86400 {
			offset = 0
		}
		var updates []update
		err := b.call(ctx, "getUpdates", map[string]any{"timeout": 25, "offset": offset, "limit": 20, "allowed_updates": []string{"message", "callback_query"}}, &updates)
		if err != nil {
			var failure apiError
			if errors.As(err, &failure) {
				if failure.code == 401 {
					return failure
				}
				delay = max(delay, time.Duration(failure.retry)*time.Second)
			}
			pause(ctx, delay)
			delay = min(time.Minute, 2*delay)
			continue
		}
		delay = time.Second
		for _, u := range updates {
			if ctx.Err() != nil {
				return nil
			}
			if u.ID < offset {
				continue
			}
			err = b.dispatch(ctx, u)
			var failure apiError
			if err != nil && !errors.As(err, &failure) {
				return err
			}
			if failure.retry > 0 {
				pause(ctx, time.Duration(failure.retry)*time.Second)
			}
			offset = u.ID + 1
		}
		if len(updates) > 0 {
			last = time.Now().Unix()
			if err = b.db.save(0, map[string]any{"telegram_offset": offset, "telegram_last": last}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (b *bot) watch(ctx context.Context) {
	var resume time.Time
	for ctx.Err() == nil {
		start := time.Now()
		var err error
		if !start.Before(resume) {
			err = b.monitor(ctx, start)
		}
		var failure apiError
		if errors.As(err, &failure) {
			resume = time.Now().Add(time.Duration(failure.retry) * time.Second)
		} else if err != nil {
			log.Print("Telegram local monitoring failed")
		}
		if err == nil || errors.As(err, &failure) {
			if err = core.WriteJSON(filepath.Join(b.c.DataDir, "bot-health.json"), map[string]string{"at": core.Now()}); err != nil {
				log.Print("Telegram heartbeat write failed")
			}
		}
		pause(ctx, max(time.Second, 30*time.Second-time.Since(start)))
	}
}
func (b *bot) worker(ctx context.Context) {
	for ctx.Err() == nil {
		if !busy(b.c.DataDir) {
			j, err := b.db.claim()
			switch {
			case err == nil:
				code := b.run(ctx, j)
				for {
					if ctx.Err() != nil {
						_ = b.db.interrupted()
						return
					}
					if err = b.db.finish(j, code); err == nil {
						break
					}
					pause(ctx, 5*time.Second)
				}
			case !errors.Is(err, sql.ErrNoRows):
				log.Print("Telegram queue unavailable")
			}
		}
		pause(ctx, 3*time.Second)
	}
}
func (b *bot) run(ctx context.Context, j job) int {
	exe, err := os.Executable()
	if err != nil || jobs[j.kind] == nil {
		return 1
	}
	args := append([]string{"--config", b.c.ConfigPath, "--wait-lock"}, jobs[j.kind]...)
	cmd := core.Command(ctx, exe, args...)
	// Allow the CLI to cancel and reap the separate process groups it owns.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	if err = cmd.Run(); err != nil {
		if cmd.ProcessState != nil {
			return cmd.ProcessState.ExitCode()
		}
		return 1
	}
	return 0
}
