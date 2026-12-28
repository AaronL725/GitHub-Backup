// Package bot owns the private Telegram controller and the local telemetry queue.
package bot

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
	_ "github.com/mattn/go-sqlite3"
)

// Keep the on-disk format shared with existing installations.
const schema = `
CREATE TABLE IF NOT EXISTS events (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT, created TEXT NOT NULL,
 kind TEXT NOT NULL, payload TEXT NOT NULL, delivered INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS events_pending ON events(sequence) WHERE delivered=0;
CREATE INDEX IF NOT EXISTS events_delivered ON events(created) WHERE delivered=1;
CREATE TABLE IF NOT EXISTS jobs (
 id TEXT PRIMARY KEY, request_key TEXT UNIQUE NOT NULL, kind TEXT NOT NULL,
 status TEXT NOT NULL, created TEXT NOT NULL, started TEXT, finished TEXT, exit_code INTEGER);
CREATE INDEX IF NOT EXISTS active_jobs ON jobs(kind) WHERE status IN ('queued','running');
CREATE TABLE IF NOT EXISTS coalesced_requests (request_key TEXT PRIMARY KEY, job_id TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS events_kind ON events(kind,sequence);
CREATE TABLE IF NOT EXISTS notification_audit (
 sequence INTEGER PRIMARY KEY, created TEXT NOT NULL, kind TEXT NOT NULL,
 status TEXT NOT NULL, error TEXT, message_id INTEGER);
CREATE TRIGGER IF NOT EXISTS bound_audit AFTER INSERT ON notification_audit BEGIN
 DELETE FROM notification_audit WHERE sequence <= NEW.sequence - 1000;
END;`

type store struct{ *sql.DB }

func openStore(root string) (*store, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(root, "telemetry.sqlite3"))
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = f.Chmod(0600)
	f.Close()
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_busy_timeout=10000&_txlock=immediate&_synchronous=FULL"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db}, nil
}

// Emit queues an event even if the bot is stopped or Telegram is unreachable.
func Emit(root, kind string, payload any) error {
	s, err := openStore(root)
	if err != nil {
		return err
	}
	defer s.Close()
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.Exec("INSERT INTO events(created,kind,payload) VALUES (?,?,?)", core.Now(), kind, string(b))
	return err
}

// Capture a high-water mark before reading the reports. A concurrent insert stays pending.
func (s *store) reports() (int64, map[string]report, error) {
	var last int64
	if err := s.QueryRow("SELECT coalesce(max(sequence),0) FROM events WHERE delivered=0").Scan(&last); err != nil {
		return 0, nil, err
	}
	upper := last
	if upper == 0 {
		upper = 1<<63 - 1
	}
	out := make(map[string]report)
	for _, kind := range []string{"all", "git", "metadata", "verify", "drill", "sync"} {
		var payload []byte
		var created string
		err := s.QueryRow("SELECT created,payload FROM events WHERE kind=? AND sequence<=? ORDER BY sequence DESC LIMIT 1", kind, upper).Scan(&created, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		var r report
		if err = json.Unmarshal(payload, &r); err != nil {
			return 0, nil, err
		}
		if r.At == "" {
			r.At = created
		}
		out[kind] = r
	}
	return last, out, nil
}

func (s *store) get(key string, out any) error {
	var data []byte
	err := s.QueryRow("SELECT value FROM kv WHERE key=?", key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// Commit suppression state and event acknowledgement together, only after delivery.
func (s *store) save(sequence int64, values map[string]any) error {
	tx, err := s.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range values {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT OR REPLACE INTO kv(key,value) VALUES (?,?)", k, string(b)); err != nil {
			return err
		}
	}
	if sequence != 0 {
		if _, err = tx.Exec("UPDATE events SET delivered=1 WHERE delivered=0 AND sequence<=?", sequence); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("DELETE FROM events WHERE delivered=1 AND created<?", time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02T15:04:05")); err != nil {
		return err
	}
	return tx.Commit()
}

var jobs = map[string][]string{
	"backup": {"sync", "--kind", "all"}, "git": {"sync", "--kind", "git"}, "metadata": {"sync", "--kind", "metadata"},
	"verify": {"verify"}, "drill": {"drill"},
}
var errFull = errors.New("task queue is full")

type job struct{ id, kind, created, status string }

func (s *store) enqueue(kind, key string) (string, bool, error) {
	if jobs[kind] == nil {
		return "", false, errors.New("unsupported Telegram job")
	}
	tx, err := s.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRow(`SELECT id FROM jobs WHERE request_key=?
 UNION ALL SELECT job_id FROM coalesced_requests WHERE request_key=? LIMIT 1`, key, key).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var count int
	err = tx.QueryRow(`SELECT count(*),coalesce(max(CASE WHEN kind=? THEN id END),'')
 FROM jobs WHERE status IN ('queued','running')`, kind).Scan(&count, &id)
	if err != nil {
		return "", false, err
	}
	created := id == ""
	if created {
		if count >= 3 {
			return "", false, errFull
		}
		var nonce [6]byte
		rand.Read(nonce[:])
		id = fmt.Sprintf("%x", nonce)
		_, err = tx.Exec("INSERT INTO jobs(id,request_key,kind,status,created) VALUES (?,?,?,'queued',?)", id, key, kind, core.Now())
	} else {
		// A replay after the active job finishes must still resolve to that job.
		_, err = tx.Exec("INSERT INTO coalesced_requests VALUES (?,?)", key, id)
	}
	if err != nil {
		return "", false, err
	}
	return id, created, tx.Commit()
}

func (s *store) claim() (j job, err error) {
	err = s.QueryRow(`UPDATE jobs SET status='running',started=? WHERE id=(
 SELECT id FROM jobs WHERE status='queued' ORDER BY created,rowid LIMIT 1)
 AND NOT EXISTS (SELECT 1 FROM jobs WHERE status='running') RETURNING id,kind`, core.Now()).Scan(&j.id, &j.kind)
	return
}
func (s *store) interrupted() error {
	_, err := s.Exec("UPDATE jobs SET status='interrupted',finished=? WHERE status='running'", core.Now())
	return err
}
func (s *store) finish(j job, code int) error {
	tx, err := s.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	status := "done"
	if code != 0 {
		status = "failed"
	}
	now := core.Now()
	result, err := tx.Exec("UPDATE jobs SET status=?,finished=?,exit_code=? WHERE id=? AND status='running'", status, now, code, j.id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	b, err := json.Marshal(map[string]any{"job_id": j.id, "kind": j.kind, "exit_code": code})
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO events(created,kind,payload) VALUES (?,'job',?)", now, string(b)); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *store) recent() ([]job, error) {
	rows, err := s.Query("SELECT id,kind,created,status FROM jobs ORDER BY created DESC,rowid DESC LIMIT 6")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.kind, &j.created, &j.status); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
