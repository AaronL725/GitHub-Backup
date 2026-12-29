package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type mockAPI func(string, string) string

func (m mockAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	response := m(filepath.Base(req.URL.Path), string(body))
	if response == "" {
		return nil, errors.New("secret-token in request URL")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
}

const ok = `{"ok":true,"result":{"message_id":123}}`

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func testBot(t *testing.T, root string, api mockAPI) *bot {
	t.Helper()
	db, err := openStore(root)
	check(t, err)
	t.Cleanup(func() { db.Close() })
	return &bot{c: core.Config{DataDir: root, TelegramUserID: 42}, db: db, zone: time.UTC, client: &http.Client{Transport: api}, endpoint: "https://test.invalid/secret-token/"}
}
func count(t *testing.T, s *store, sql string) int {
	t.Helper()
	var n int
	check(t, s.QueryRow("SELECT count(*) FROM "+sql).Scan(&n))
	return n
}
func TestQueue(t *testing.T) {
	root := t.TempDir()
	s := testBot(t, root, nil).db
	if _, _, err := s.enqueue("restore", "x"); err == nil {
		t.Fatal("accepted unsafe job")
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			_, _, err := s.enqueue("backup", fmt.Sprint(i))
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if count(t, s, "jobs") != 1 {
		t.Fatal("duplicate jobs")
	}
	for _, k := range []string{"verify", "drill"} {
		_, _, err := s.enqueue(k, k)
		check(t, err)
	}
	if _, _, err := s.enqueue("git", "4th"); !errors.Is(err, errFull) {
		t.Fatal(err)
	}
	j, err := s.claim()
	check(t, err)
	if _, err = s.claim(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("parallel work", err)
	}
	check(t, s.finish(j, 0))
	check(t, s.finish(j, 0))
	if count(t, s, "events WHERE kind='job'") != 1 {
		t.Fatal("duplicate event")
	}
	_, err = s.claim()
	check(t, err)
	check(t, s.Close())
	s = testBot(t, root, nil).db
	check(t, s.interrupted())
	for i := range 8 {
		id, created, err := s.enqueue("backup", fmt.Sprint(i))
		check(t, err)
		if created || id != j.id {
			t.Fatal("replayed request")
		}
	}
	list, err := s.recent()
	check(t, err)
	if len(list) != 3 || list[1].status != "interrupted" {
		t.Fatal(list)
	}
	info, err := os.Stat(filepath.Join(root, "telemetry.sqlite3"))
	check(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
}
func TestLegacyRetentionAndPending(t *testing.T) {
	root := t.TempDir()
	s := testBot(t, root, nil).db
	_, err := s.Exec(`INSERT INTO events(created,kind,payload,delivered) VALUES ('2000-01-01','git','{}',1),('2000-01-01','git','{}',0)`)
	check(t, err)
	check(t, s.save(0, nil))
	if count(t, s, "events WHERE delivered=0") != 1 || count(t, s, "events WHERE delivered=1") != 0 {
		t.Fatal("lost pending events or retained expired events")
	}
	last, _, err := s.reports()
	check(t, err)
	check(t, Emit(root, "job", map[string]int{"exit_code": 0}))
	check(t, s.save(last, nil))
	if count(t, s, "events WHERE delivered=0 AND kind='job'") != 1 {
		t.Fatal("acknowledged unseen event")
	}
	var a, b, c int
	var plan string
	check(t, s.QueryRow("EXPLAIN QUERY PLAN SELECT * FROM events WHERE delivered=0 ORDER BY sequence LIMIT 20").Scan(&a, &b, &c, &plan))
	if !strings.Contains(plan, "events_pending") {
		t.Fatal(plan)
	}
}
func TestPrivateMenuAndReplay(t *testing.T) {
	var calls []string
	b := testBot(t, t.TempDir(), func(method, body string) string {
		if method == "setMyCommands" && !strings.Contains(body, `"scope":{"chat_id":42,"type":"chat"}`) {
			t.Fatal(body)
		}
		if method == "sendMessage" && !strings.Contains(body, `"protect_content":true`) {
			t.Fatal(body)
		}
		if method == "editMessageText" && !strings.Contains(body, `"message_id":19`) {
			t.Fatal(body)
		}
		calls = append(calls, method)
		return ok
	})
	ctx := t.Context()
	check(t, b.register(ctx))
	var u update
	check(t, json.Unmarshal([]byte(`{"update_id":111,"message":{"from":{"id":42},"chat":{"id":42,"type":"group"},"text":"/backup"}}`), &u))
	check(t, b.dispatch(ctx, u))
	u.Message.Chat.Type = "private"
	u.Message.From.ID = 41
	check(t, b.dispatch(ctx, u))
	u.Message.From.ID = 42
	u.Message.Chat.ID = 45
	check(t, b.dispatch(ctx, u))
	u.Message.Chat.ID = 42
	u.Message.Text = "/status"
	check(t, b.dispatch(ctx, u))
	if count(t, b.db, "jobs") != 0 {
		t.Fatal("unauthorized action")
	}
	check(t, json.Unmarshal([]byte(`{"update_id":112,"callback_query":{"id":"q","from":{"id":42},"data":"run:verify","message":{"message_id":19,"chat":{"id":42,"type":"private"}}}}`), &u))
	for range 2 {
		check(t, b.dispatch(ctx, u))
	}
	u.Callback.Data = "view:backup"
	check(t, b.dispatch(ctx, u))
	if count(t, b.db, "jobs") != 1 || count(t, b.db, "jobs WHERE kind='verify'") != 1 {
		t.Fatal("duplicate job or unexpected view mutation")
	}
	if got := strings.Join(calls, ","); got != "setMyCommands,sendMessage,answerCallbackQuery,editMessageText,answerCallbackQuery,editMessageText,answerCallbackQuery" {
		t.Fatal(got)
	}
}
func TestQuietDeliveryAndRecovery(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	now := time.Now().UTC()
	var sent []string
	api := func(method, body string) string {
		if method != "sendMessage" || strings.Contains(body, "sensitive") || strings.Contains(body, "12345678") {
			t.Fatal(method, body)
		}
		sent = append(sent, body)
		if len(sent) == 1 {
			return `{"ok":false,"error_code":429,"description":"sensitive","parameters":{"retry_after":25}}`
		}
		return ok
	}
	b := testBot(t, root, api)
	emit := func(kind string, issues ...issue) {
		now = now.Add(time.Second)
		check(t, Emit(root, kind, report{At: now.Format(time.RFC3339Nano), Errors: issues}))
	}
	failure := issue{Repo: "12345678", Stage: "verify", Error: "sensitive"}
	emit("verify", failure)
	check(t, b.monitor(ctx, now))
	emit("verify")
	emit("deployment")
	emit("job")
	check(t, b.monitor(ctx, now))
	if len(sent) != 0 {
		t.Fatal("startup, success or recovery notice")
	}
	emit("verify", failure, issue{Repo: "2", Stage: "verify", Error: "sensitive"})
	err := b.monitor(ctx, now)
	var e apiError
	if !errors.As(err, &e) || e.retry != 25 || strings.Contains(err.Error(), "sensitive") {
		t.Fatal(err)
	}
	if count(t, b.db, "events WHERE delivered=0") != 1 {
		t.Fatal("event acknowledged too soon")
	}
	check(t, b.monitor(ctx, now))
	if len(sent) != 2 || !strings.Contains(sent[1], "2 项") {
		t.Fatal(sent)
	}
	check(t, b.db.Close())
	b = testBot(t, root, api)
	check(t, b.monitor(ctx, now))
	emit("verify", failure)
	check(t, b.monitor(ctx, now))
	if len(sent) != 2 {
		t.Fatal("repeated reminder")
	}
	emit("verify")
	check(t, b.monitor(ctx, now))
	emit("verify", failure)
	check(t, b.monitor(ctx, now))
	if len(sent) != 3 {
		t.Fatal("failed to rearm")
	}
	if count(t, b.db, "notification_audit WHERE kind='alert' AND status='failed' AND error='telegram error 429'") != 1 || count(t, b.db, "notification_audit WHERE message_id=123 AND status='sent'") != 2 {
		t.Fatal("audit")
	}
	_, err = b.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1001) INSERT INTO notification_audit(created,kind,status) SELECT 'now','reply','sent' FROM n`)
	check(t, err)
	if count(t, b.db, "notification_audit") != 1000 {
		t.Fatal("unbounded audit")
	}
}
func TestDebounce(t *testing.T) {
	now := time.Now()
	v := view{Discovery: core.Now(), Last: report{At: "a"}, problems: []issue{{Stage: "git", Error: "permission denied"}}}
	state := map[string]incident{}
	step := func(after time.Duration, n int) {
		t.Helper()
		var alerts []issue
		state, alerts = v.changes(state, now.Add(after))
		if len(alerts) != n {
			t.Fatalf("expected %d alerts, got %+v", n, alerts)
		}
	}
	step(0, 0)
	step(time.Hour, 0)
	v.Last.At = "b"
	step(time.Hour, 1)
	step(48*time.Hour, 0)
	v.problems = []issue{{Stage: "git", Error: "network unavailable"}}
	step(0, 0)
	v.problems = []issue{{Stage: "git", Error: "permission denied"}}
	step(time.Hour, 0)
	v.problems = nil
	step(0, 0)
	v.problems = []issue{{Stage: "verify", Error: "connection timed out"}}
	step(0, 0)
	step(time.Hour, 0)
	v.Last.At = "retry"
	step(29*time.Minute, 0)
	step(31*time.Minute, 1)
	step(2*time.Hour, 0)
	v.problems = []issue{{Stage: "audit", Error: "destination was public, upload stopped for privacy repair"}}
	step(0, 1)
	v.problems = nil
	v.stale = true
	step(0, 0)
	step(59*time.Minute, 0)
	step(time.Hour, 1)
	step(24*time.Hour, 0)
}
func TestExistingStateAndPrivacy(t *testing.T) {
	b := testBot(t, t.TempDir(), nil)
	files := map[string]string{
		"state":         `{"last_discovery":"2025-01-01T00:00:00Z","repositories":{"1":{"name":"<sensitive>","source_status":"not_listed_preserved","git_snapshot":"g","metadata_snapshot":"m","published_at":"a","publish_pending":true},"2":{"source_status":"excluded_preserved"}}}`,
		"verify-result": `{"at":"2025-01-01T00:00:00Z","errors":[{"stage":"verify","repo_id":"1","error":"sensitive"}]}`,
		"drill-result":  `{"at":"2025-01-01T00:00:00Z","errors":[]}`,
	}
	for name, s := range files {
		check(t, os.WriteFile(filepath.Join(b.c.DataDir, name+".json"), []byte(s), 0600))
	}
	v, _, err := b.snapshot(time.Now())
	check(t, err)
	card := b.status(v)
	if len(v.Repos) != 1 || v.preserved != 1 || v.published != 0 || !strings.Contains(card, "归档校验失败") || !strings.Contains(card, "恢复演练通过") {
		t.Fatal(card)
	}
	page, _, _ := repoPage(v, false, 0)
	if strings.Contains(page+card+problems(v.issues(), false), "sensitive") {
		t.Fatal("privacy leak")
	}
	page, _, _ = repoPage(v, true, 0)
	if !strings.Contains(page, "&lt;sensitive&gt;") {
		t.Fatal(page)
	}
	if !strings.Contains(restore, "ghbackup restore --repo-id ID --target /restore/recovered-ID") {
		t.Fatal(restore)
	}
}
func TestPollAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seq := 0
	b := testBot(t, t.TempDir(), func(method, body string) string {
		if method == "getUpdates" {
			seq++
			if seq == 1 {
				return `{"ok":true,"result":[{"update_id":4,"message":{"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"/backup"}}]}`
			}
			if !strings.Contains(body, `"offset":5`) {
				t.Fatal(body)
			}
			cancel()
			return `{"ok":true,"result":[]}`
		}
		if method == "sendMessage" {
			return ""
		}
		return ok
	})
	check(t, b.db.save(0, map[string]any{"telegram_offset": int64(500), "telegram_last": time.Now().Add(-8 * 24 * time.Hour).Unix()}))
	check(t, b.poll(ctx))
	var offset int64
	check(t, b.db.get("telegram_offset", &offset))
	if offset != 5 || count(t, b.db, "jobs") != 1 {
		t.Fatal("lost update")
	}
	if count(t, b.db, "notification_audit WHERE error LIKE '%secret%'") != 0 {
		t.Fatal("leaked token")
	}
	if err := Serve(ctx, core.Config{}); err == nil {
		t.Fatal("invalid credentials accepted")
	}
}

func TestSpaceAlertRequiresFreshFailure(test *testing.T) {
	now := time.Now().UTC()
	failed := issue{Stage: "metadata", Error: "export: " + core.ErrSpace.Error()}
	sample := view{problems: []issue{failed}, observed: map[issue]string{failed: now.Format(time.RFC3339Nano)}}
	state, _ := sample.changes(map[string]incident{}, now)
	sample.Last.At = now.Add(15 * time.Minute).Format(time.RFC3339Nano)
	state, alerts := sample.changes(state, now.Add(16*time.Minute))
	if len(alerts) != 0 {
		test.Fatal("an unrelated run confirmed an old disk failure")
	}
	sample.observed[failed] = now.Add(20 * time.Minute).Format(time.RFC3339Nano)
	state, alerts = sample.changes(state, now.Add(21*time.Minute))
	if len(alerts) != 1 || alerts[0].Stage != "space" {
		test.Fatal("missed repeated disk failure", alerts)
	}
	_, alerts = sample.changes(state, now.Add(time.Hour))
	if len(alerts) != 0 {
		test.Fatal("duplicate disk alert")
	}
}

func TestDiskPressureDuringBackup(t *testing.T) {
	now := time.Now()
	sample := view{low: true, busy: true, disk: core.Disk{Free: 900 << 20}}
	state, alerts := sample.changes(map[string]incident{}, now)
	if len(alerts) != 0 {
		t.Fatal("temporary disk usage triggered an alert")
	}
	sample.low = false
	state, alerts = sample.changes(state, now.Add(time.Minute))
	if len(alerts) != 0 || len(state) != 0 {
		t.Fatal("a short-lived dip persisted")
	}
	sample.problems = []issue{{Stage: "metadata", Error: "export: " + core.ErrSpace.Error()}}
	state, alerts = sample.changes(state, now.Add(2*time.Minute))
	if len(alerts) != 0 {
		t.Fatal("premature disk alert")
	}
	sample.low = true
	state, alerts = sample.changes(state, now.Add(12*time.Minute))
	if len(alerts) != 1 || alerts[0].Stage != "space" {
		t.Fatal(alerts)
	}
	sample.low = false
	_, alerts = sample.changes(state, now.Add(time.Hour))
	if len(alerts) != 0 {
		t.Fatal("disk fluctuation duplicated the incident")
	}
}

func TestDiskWriteFailureAndRecovery(t *testing.T) {
	calls := 0
	b := testBot(t, t.TempDir(), func(method, body string) string { calls++; return ok })
	ctx := t.Context()
	now := time.Now()
	check(t, b.monitor(ctx, now))
	b.c.MinimumFreeBytes = 1 << 60
	check(t, b.monitor(ctx, now))
	now = now.Add(11 * time.Minute)
	_, err := b.db.Exec("PRAGMA query_only=ON")
	check(t, err)
	for range 2 {
		if err = b.monitor(ctx, now); err == nil {
			t.Fatal("write succeeded on read-only store")
		}
	}
	_, err = b.db.Exec("PRAGMA query_only=OFF")
	check(t, err)
	check(t, b.monitor(ctx, now))
	if calls != 1 {
		t.Fatal("repeated delivery after commit error", calls)
	}
	b.c.MinimumFreeBytes = 0
	check(t, b.monitor(ctx, now))
	b.c.MinimumFreeBytes = 1 << 60
	check(t, b.monitor(ctx, now))
	check(t, b.monitor(ctx, now.Add(11*time.Minute)))
	if calls != 2 {
		t.Fatal("did not detect new low-space incident", calls)
	}
}

func TestHeartbeatAndShutdown(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := testBot(t, root, nil)
	done := make(chan struct{})
	go func() { defer close(done); b.watch(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	var heartbeat struct{ At string }
	for time.Now().Before(deadline) {
		if core.ReadJSON(filepath.Join(root, "bot-health.json"), &heartbeat) == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("monitor failed to stop")
	}
	if parsed(heartbeat.At).IsZero() {
		t.Fatal("missing heartbeat")
	}
}
func TestConfirmIndependentRuns(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	now := time.Now().UTC()
	sent := 0
	b := testBot(t, root, func(method, body string) string { sent++; return ok })
	check(t, b.monitor(ctx, now))
	failure := issue{Stage: "archive", Error: "permission denied"}
	run := func(kind string, issues ...issue) {
		now = now.Add(15 * time.Minute)
		check(t, Emit(root, kind, report{At: now.Format(time.RFC3339Nano), Errors: issues}))
		check(t, b.monitor(ctx, now))
	}
	run("metadata", failure)
	run("git")
	if sent != 0 {
		t.Fatal("an unrelated successful run confirmed the incident")
	}
	run("metadata", failure)
	if sent != 1 {
		t.Fatal("missing confirmation")
	}
	check(t, b.monitor(ctx, now))
	run("git")
	if sent != 1 {
		t.Fatal("duplicate reminder")
	}
}
