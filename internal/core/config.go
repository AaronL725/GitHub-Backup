package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	ConfigPath            string `toml:"-" json:"-"`
	SourceOwner           string `toml:"source_owner"`
	DestinationOwner      string `toml:"destination_owner"`
	SourceToken           string `toml:"source_token" json:"-"`
	DestinationToken      string `toml:"destination_token" json:"-"`
	DataDir               string `toml:"data_dir"`
	DriveRepository       string `toml:"drive_repository"`
	DriveClientID         string `toml:"drive_client_id" json:"-"`
	DriveClientSecret     string `toml:"drive_client_secret" json:"-"`
	DriveRefreshToken     string `toml:"drive_refresh_token" json:"-"`
	TelegramToken         string `toml:"telegram_token" json:"-"`
	TelegramUserID        int64  `toml:"telegram_user_id" json:"-"`
	TelegramShowRepoNames bool   `toml:"telegram_show_repo_names"`
	TelegramTimezone      string `toml:"telegram_timezone"`
	// Accept old configuration without enabling recurring messages.
	TelegramReminderSeconds         int     `toml:"telegram_reminder_seconds"`
	TelegramDailyDigestHour         int     `toml:"telegram_daily_digest_hour"`
	MinimumFreeBytes                int64   `toml:"minimum_free_bytes"`
	LocalStorageLimitBytes          int64   `toml:"local_storage_limit_bytes"`
	EvictCompletedCache             bool    `toml:"evict_completed_cache"`
	RestoreRetentionHours           int     `toml:"restore_retention_hours"`
	CommandTimeoutSeconds           int     `toml:"command_timeout_seconds"`
	HTTPTimeoutSeconds              int     `toml:"http_timeout_seconds"`
	APIRetries                      int     `toml:"api_retries"`
	EmptyWikiIDs                    []int64 `toml:"empty_wiki_ids"`
	AttestUninitializedWikis        bool    `toml:"attest_uninitialized_wikis"`
	IncludeRepoIDs                  []int64 `toml:"include_repo_ids"`
	ProtectedDestinationIDs         []int64 `toml:"protected_destination_ids"`
	DestinationWriteCooldownSeconds int     `toml:"destination_write_cooldown_seconds"`
}

func (c Config) String() string   { return "Config{redacted}" }
func (c Config) GoString() string { return c.String() }

func Load(path string) (Config, error) {
	c := Config{DataDir: "/var/lib/ghbackup", DriveRepository: "gdrive:GitHub-Backup", MinimumFreeBytes: 1 << 30, RestoreRetentionHours: 24, CommandTimeoutSeconds: 14400, HTTPTimeoutSeconds: 60, APIRetries: 5, TelegramTimezone: "Asia/Shanghai", DestinationWriteCooldownSeconds: 3600}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return Config{}, errors.New("config must be a private regular file (0600 or 0400)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	if err = toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c); err != nil {
		return Config{}, errors.New("invalid config.toml key or value")
	}
	c.ConfigPath, err = filepath.Abs(path)
	if err != nil {
		return Config{}, err
	}
	c.DataDir = filepath.Clean(c.DataDir)
	if !filepath.IsAbs(c.DataDir) || c.DataDir == "/" || Within(c.DataDir, c.ConfigPath) {
		return Config{}, errors.New("use a dedicated absolute data_dir outside the config")
	}
	name := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	if !name.MatchString(c.SourceOwner) || !name.MatchString(c.DestinationOwner) || strings.EqualFold(c.SourceOwner, c.DestinationOwner) {
		return Config{}, errors.New("invalid or identical GitHub accounts")
	}
	for _, ids := range [][]int64{c.IncludeRepoIDs, c.EmptyWikiIDs, c.ProtectedDestinationIDs} {
		seen := map[int64]bool{}
		for _, id := range ids {
			if id <= 0 || seen[id] {
				return Config{}, errors.New("repository IDs must be distinct positive integers")
			}
			seen[id] = true
		}
	}
	if c.MinimumFreeBytes < 0 || c.LocalStorageLimitBytes < 0 || c.LocalStorageLimitBytes > 0 && c.MinimumFreeBytes >= c.LocalStorageLimitBytes || c.RestoreRetentionHours < 1 || c.RestoreRetentionHours > 876000 {
		return Config{}, errors.New("invalid storage budget or retention")
	}
	if c.APIRetries < 0 || c.APIRetries > 10 || c.HTTPTimeoutSeconds <= 0 || c.HTTPTimeoutSeconds > 86400 || c.CommandTimeoutSeconds <= 0 || c.CommandTimeoutSeconds > 604800 || c.DestinationWriteCooldownSeconds < 60 || c.DestinationWriteCooldownSeconds > 86400 {
		return Config{}, errors.New("invalid retry or timeout settings")
	}
	if _, err = time.LoadLocation(c.TelegramTimezone); err != nil {
		return Config{}, errors.New("invalid timezone")
	}
	if c.DriveRepository == "" || strings.HasPrefix(c.DriveRepository, "-") || strings.TrimSpace(strings.TrimPrefix(c.DriveRepository, "gdrive:")) == "" {
		return Config{}, errors.New("invalid Drive directory")
	}
	for _, s := range []string{c.DriveClientID, c.DriveClientSecret, c.DriveRefreshToken, c.SourceToken, c.DestinationToken, c.TelegramToken} {
		if strings.ContainsAny(s, "\x00\r\n") {
			return Config{}, errors.New("invalid credential format")
		}
	}
	return c, nil
}

func (c Config) RcloneConfig() (string, error) {
	path := filepath.Join(c.DataDir, "runtime", "rclone.conf")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	fields := map[string]string{}
	var active bool
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			active = line == "[gdrive]"
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && active {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	var token struct {
		Refresh string `json:"refresh_token"`
	}
	if fields["client_id"] == c.DriveClientID && fields["client_secret"] == c.DriveClientSecret && json.Unmarshal([]byte(fields["token"]), &token) == nil && token.Refresh == c.DriveRefreshToken {
		return path, nil
	}
	// A nonempty expired token lets rclone refresh a new installation.
	value, _ := json.Marshal(map[string]string{"access_token": "refresh-required", "refresh_token": c.DriveRefreshToken, "expiry": "2000-01-01T00:00:00Z"})
	text := "[gdrive]\ntype = drive\nscope = drive\nclient_id = " + c.DriveClientID + "\nclient_secret = " + c.DriveClientSecret + "\ntoken = " + string(value) + "\n"
	return path, WriteFile(path, []byte(text))
}
