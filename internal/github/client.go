package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type object = map[string]any

var (
	ErrNotFound = errors.New("GitHub API failed (HTTP 404)")
	ErrCooldown = errors.New("GitHub destination write cooldown is active; Drive collection continues")
	errDenied   = errors.New("GitHub mutation refused")
	validName   = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

const api = "https://api.github.com"

type Client struct {
	cfg      core.Config
	writable bool
	http     *http.Client
}

func New(cfg core.Config, writable bool) *Client {
	return &Client{cfg: cfg, writable: writable, http: &http.Client{CheckRedirect: redirect}}
}
func redirect(req *http.Request, via []*http.Request) error {
	u := req.URL
	if len(via) > 5 || via[0].Method != "GET" || u.Scheme != "https" || u.User != nil || u.Port() != "" || (u.Host != "github.com" && u.Host != "api.github.com" && !strings.HasSuffix(u.Host, ".githubusercontent.com")) {
		return errors.New("refused untrusted GitHub redirect")
	}
	for _, prev := range via {
		if prev.URL.Host != u.Host {
			req.Header.Del("Authorization")
			break
		}
	}
	return nil
}
func (c *Client) cooldown() string { return filepath.Join(c.cfg.DataDir, "destination-backoff.json") }
func (c *Client) CheckWrite() error {
	if !c.writable {
		return errDenied
	}
	var v struct{ Until float64 }
	if err := core.ReadJSON(c.cooldown(), &v); err != nil && !os.IsNotExist(err) {
		return err
	}
	if v.Until > float64(time.Now().Unix()) {
		return ErrCooldown
	}
	return nil
}
func valid(s string) bool   { return validName.MatchString(s) && s != "." && s != ".." }
func asString(v any) string { s, _ := v.(string); return s }
func positive(v any) (int64, error) {
	n, e := strconv.ParseInt(fmt.Sprint(v), 10, 64)
	if e != nil || n < 1 {
		return 0, errors.New("invalid GitHub identifier")
	}
	return n, nil
}
func (c *Client) allow(ctx context.Context, method, path string, body object) error {
	if err := c.CheckWrite(); err != nil {
		return err
	}
	if method == "POST" && path == "/user/repos" && body["private"] == true && valid(asString(body["name"])) {
		return nil
	}
	p := strings.Split(path, "/")
	if len(p) < 4 || p[1] != "repos" || !strings.EqualFold(p[2], c.cfg.DestinationOwner) || !valid(p[2]) || !valid(p[3]) {
		return errDenied
	}
	switch {
	case method == "PATCH" && len(p) == 4 && len(body) > 0:
		for k, v := range body {
			switch k {
			case "private":
				if v != true {
					return errDenied
				}
			case "name":
				if !valid(asString(v)) {
					return errDenied
				}
			case "default_branch":
				if asString(v) == "" {
					return errDenied
				}
			default:
				return errDenied
			}
		}
	case method == "PUT" && len(p) == 6 && p[4] == "actions" && p[5] == "permissions" && len(body) == 1 && body["enabled"] == false:
	default:
		return errDenied
	}
	if len(c.cfg.ProtectedDestinationIDs) > 0 {
		target, err := c.Get(ctx, strings.Join(p[:4], "/"))
		if err != nil {
			return err
		}
		id, err := positive(target["id"])
		if err != nil || slices.Contains(c.cfg.ProtectedDestinationIDs, id) {
			return errors.New("destination repository protected or invalid")
		}
	}
	return nil
}
func (c *Client) Get(ctx context.Context, path string) (object, error) {
	return c.Call(ctx, "GET", path, nil)
}
func (c *Client) Call(ctx context.Context, method, path string, body object) (object, error) {
	if method != "GET" {
		if err := c.allow(ctx, method, path, body); err != nil {
			return nil, err
		}
	}
	var v object
	err := c.json(ctx, method, path, body, &v)
	if err == nil && method == "GET" && v == nil {
		return nil, errors.New("missing GitHub resource")
	}
	return v, err
}
func (c *Client) Pages(ctx context.Context, path string) ([]object, error) {
	all := []object{}
	err := c.each(ctx, path, func(page []object) error { all = append(all, page...); return nil })
	return all, err
}
func (c *Client) each(ctx context.Context, path string, visit func([]object) error) error {
	u, err := url.ParseRequestURI(path)
	if err != nil || u.IsAbs() {
		return errors.New("invalid GitHub collection path")
	}
	q := u.Query()
	q.Set("per_page", "100")
	for i := 1; i <= 10000; i++ {
		q.Set("page", strconv.Itoa(i))
		u.RawQuery = q.Encode()
		var page []object
		if err := c.json(ctx, "GET", u.String(), nil, &page); err != nil {
			return err
		}
		if page == nil {
			return errors.New("invalid GitHub collection")
		}
		if err := visit(page); err != nil {
			return err
		}
		if len(page) < 100 {
			return nil
		}
	}
	return errors.New("GitHub pagination did not terminate")
}
func (c *Client) json(ctx context.Context, method, path string, body object, out any) error {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return errors.New("expected a GitHub API path")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(c.cfg.HTTPTimeoutSeconds, 1))*time.Second)
	defer cancel()
	resp, err := c.request(ctx, method, api+path, body, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 204 && method != "GET" {
		return nil
	}
	d := json.NewDecoder(io.LimitReader(resp.Body, 32<<20))
	d.UseNumber()
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid or oversized GitHub JSON response")
	}
	return nil
}
func (c *Client) request(ctx context.Context, method, addr string, body object, accept string) (*http.Response, error) {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, addr, bytes.NewReader(data))
		if err != nil {
			return nil, errors.New("invalid GitHub request")
		}
		if req.URL.Host == "api.github.com" || req.URL.Host == "github.com" && strings.HasPrefix(req.URL.Path, "/user-attachments/") {
			token := c.cfg.SourceToken
			if c.writable {
				token = c.cfg.DestinationToken
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("User-Agent", "ghbackup/2")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", accept)
		resp, err := c.http.Do(req)
		delay := 1 << min(i, 5)
		mutation := method != "GET" && addr != api+"/graphql" && addr != api+"/markdown"
		if err == nil {
			status := resp.StatusCode
			if status >= 200 && status < 300 {
				return resp, nil
			}
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
			resp.Body.Close()
			if status == 404 {
				return nil, ErrNotFound
			}
			err = fmt.Errorf("GitHub API failed (HTTP %d)", status)
			if status == 403 || status == 429 {
				after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
				delay = max(delay, after)
				message := strings.ToLower(string(msg))
				secondary := strings.Contains(message, "secondary rate limit") || strings.Contains(message, "temporarily blocked from content creation")
				if mutation && (secondary || after > 0 || status == 429) {
					seconds := max(c.cfg.DestinationWriteCooldownSeconds, delay)
					if err := core.WriteJSON(c.cooldown(), object{"until": time.Now().Unix() + int64(seconds), "seconds": seconds, "reason": "secondary_content_creation_rate_limit"}); err != nil {
						return nil, err
					}
					return nil, ErrCooldown
				}
				if resp.Header.Get("X-RateLimit-Remaining") == "0" || (status == 403 && !secondary && after == 0) {
					return nil, err
				}
			} else if status < 500 {
				return nil, err
			}
		} else {
			err = errors.New("GitHub network request failed")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// A failed transport can still have committed a write. Rediscover before retrying.
		if mutation || i >= c.cfg.APIRetries || delay > 60 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(delay) * time.Second):
		}
	}
}
