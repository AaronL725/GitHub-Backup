package backup

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type object = map[string]any

func str(m object, key string) string { s, _ := m[key].(string); return s }
func id(m object) int64               { n, _ := strconv.ParseInt(fmt.Sprint(m["id"]), 10, 64); return n }
func validID(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}
func exists(path string) bool { _, err := os.Lstat(path); return err == nil }
func age(timestamp string) time.Duration {
	t, _ := time.Parse(time.RFC3339Nano, timestamp)
	return time.Since(t)
}

type State struct {
	Schema        int                `json:"schema"`
	Format        string             `json:"archive_format"`
	SourceID      int64              `json:"source_owner_id,omitempty"`
	DestinationID int64              `json:"destination_owner_id,omitempty"`
	Discovery     string             `json:"last_discovery,omitempty"`
	Repos         map[string]*repo   `json:"repositories"`
	Last          *Report            `json:"last_run,omitempty"`
	Runs          map[string]*Report `json:"runs,omitempty"`
}
type repo struct {
	MissingSince string   `json:"source_missing_since,omitempty"`
	Name         string   `json:"name"`
	FullName     string   `json:"full_name"`
	Aliases      []string `json:"aliases"`
	Status       string   `json:"source_status"`
	Source       object   `json:"source"`
	TargetID     int64    `json:"target_id,omitempty"`
	Target       string   `json:"target_name,omitempty"`
	Pending      *intent  `json:"pending,omitempty"`
	Queued       bool     `json:"drive_pending,omitempty"`
	GitSnapshot  string   `json:"git_snapshot,omitempty"`
	GitAt        string   `json:"git_archived_at,omitempty"`
	GitChecked   string   `json:"git_checked_at,omitempty"`
	GitLocal     bool     `json:"git_local_capture"`
	GitRetry     bool     `json:"git_retry"`
	MetaSnapshot string   `json:"metadata_snapshot,omitempty"`
	MetaAt       string   `json:"metadata_archived_at,omitempty"`
	MetaChecked  string   `json:"metadata_checked_at,omitempty"`
	MetaFull     string   `json:"metadata_full_at,omitempty"`
	MetaLocal    bool     `json:"metadata_local_capture"`
	MetaForce    bool     `json:"metadata_force_full"`
	Hash         string   `json:"metadata_content_hash,omitempty"`
	Publish      bool     `json:"publish_pending"`
	Published    string   `json:"published_at,omitempty"`
	Failures     int      `json:"publish_failures,omitempty"`
	Retry        string   `json:"publish_retry_at,omitempty"`
}
type intent struct {
	Category string `json:"category"`
	Ready    bool   `json:"ready"`
	Started  string `json:"started_at"`
	Full     bool   `json:"full"`
	Hash     string `json:"content_hash,omitempty"`
}
type Issue struct {
	ID    string `json:"repo_id,omitempty"`
	Stage string `json:"stage"`
	Error string `json:"error"`
}
type Report struct {
	At     string  `json:"at"`
	Kind   string  `json:"kind"`
	Errors []Issue `json:"errors"`
	ID     string  `json:"repo_id,omitempty"`
}

func (r *Report) add(rid, stage string, err error) {
	if err != nil {
		r.Errors = append(r.Errors, Issue{rid, stage, err.Error()})
	}
}
func (s *State) ids() []string { return slices.Sorted(maps.Keys(s.Repos)) }
func (s *State) Initial() bool {
	if s.Discovery == "" {
		return true
	}
	for _, r := range s.Repos {
		if r.Status == "accessible" && (r.GitSnapshot == "" || r.MetaSnapshot == "") {
			return true
		}
	}
	return false
}
func ReadState(root string) (*State, error) {
	var s State
	err := core.ReadJSON(filepath.Join(root, "state.json"), &s)
	if os.IsNotExist(err) {
		return &State{Schema: 1, Format: "plain-files", Repos: map[string]*repo{}, Runs: map[string]*Report{}}, nil
	}
	if err != nil {
		return nil, err
	}
	if s.Schema != 1 || s.Repos == nil || s.Format != "" && s.Format != "plain-files" {
		return nil, errors.New("unknown backup state format")
	}
	for rid, r := range s.Repos {
		if !validID(rid) || r == nil || r.Pending != nil && r.Pending.Category != "git" && r.Pending.Category != "metadata" {
			return nil, errors.New("invalid state record")
		}
	}
	if s.Runs == nil {
		s.Runs = map[string]*Report{}
	}
	return &s, nil
}
func Status(c core.Config, maxAge time.Duration) (object, bool, error) {
	s, err := ReadState(c.DataDir)
	if err != nil {
		return nil, false, err
	}
	disk, err := core.Usage(c.DataDir)
	if err != nil {
		return nil, false, err
	}
	ok := s.Discovery != "" && disk.Free >= c.MinimumFreeBytes
	rows := []object{}
	for _, rid := range s.ids() {
		r := s.Repos[rid]
		if r.Status == "excluded_preserved" {
			continue
		}
		stale := r.Status == "accessible" && maxAge > 0 && (age(r.GitChecked) > maxAge || age(r.MetaChecked) > maxAge)
		if stale || r.Pending != nil || r.Queued || r.Publish || r.GitSnapshot == "" || r.MetaSnapshot == "" || r.Status != "accessible" && r.Status != "not_listed_preserved" {
			ok = false
		}
		rows = append(rows, object{"repo_id": rid, "name": r.Name, "source_status": r.Status, "target_name": r.Target, "git_archived_at": r.GitAt, "metadata_archived_at": r.MetaAt, "metadata_full_at": r.MetaFull, "git_checked_at": r.GitChecked, "metadata_checked_at": r.MetaChecked, "published_at": r.Published, "pending": r.Pending, "publish_pending": r.Publish, "publish_retry_at": r.Retry, "drive_pending": r.Queued, "stale": stale})
	}
	for _, kind := range []string{"verify", "drill"} {
		var r Report
		err = core.ReadJSON(filepath.Join(c.DataDir, kind+"-result.json"), &r)
		if err == nil {
			s.Runs[kind] = &r
		} else if !os.IsNotExist(err) {
			return nil, false, err
		}
	}
	for _, r := range s.Runs {
		if r == nil || len(r.Errors) > 0 {
			ok = false
		}
	}
	return object{"healthy": ok, "repositories": rows, "last_run": s.Last, "task_runs": s.Runs, "last_discovery": s.Discovery, "storage": disk, "coverage_exclusions": Exclusions}, ok, nil
}
