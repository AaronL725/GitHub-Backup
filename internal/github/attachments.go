package github

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type manifest struct {
	Attachments []struct {
		URL     string `json:"url"`
		Name    string `json:"saved_as"`
		Size    *int64 `json:"size_bytes"`
		Success bool   `json:"success"`
	} `json:"attachments"`
}

var (
	attachmentLink = regexp.MustCompile(`https://(?:(?:private-)?user-images\.githubusercontent\.com/|github\.com/(?:user-attachments|[\w.-]+/[\w.-]+)/(?:assets|files)/)[^\s\x60<>"'\)\]]+`)
	code           = regexp.MustCompile("(?s)\x60\x60\x60.*?\x60\x60\x60|\x60[^\x60]*\x60")
)

func links(item object, visit func(string)) {
	for _, raw := range attachmentLink.FindAllString(code.ReplaceAllString(asString(item["body"]), ""), -1) {
		visit(strings.TrimRight(raw, ".,;:!"))
	}
	for _, key := range []string{"comment_data", "review_data", "comment_regular_data", "reply_data"} {
		switch list := item[key].(type) {
		case []object:
			for _, v := range list {
				links(v, visit)
			}
		case []any:
			for _, v := range list {
				obj, _ := v.(object)
				links(obj, visit)
			}
		}
	}
}
func (e *exporter) attachments(ctx context.Context, dir, kind string, id int64, item object) error {
	dir = filepath.Join(dir, "attachments", fmt.Sprint(id))
	path := filepath.Join(dir, "manifest.json")
	var m object
	if err := core.ReadJSON(path, &m); err != nil && !os.IsNotExist(err) {
		return err
	}
	records, _ := m["attachments"].([]any)
	seen := map[string]bool{}
	kept := []any{}
	for _, v := range records {
		a, _ := v.(object)
		name := asString(a["saved_as"])
		if a["success"] == true && name == filepath.Base(name) {
			if info, err := os.Lstat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() && (a["size_bytes"] == nil || fmt.Sprint(a["size_bytes"]) == fmt.Sprint(info.Size())) {
				seen[asString(a["url"])] = true
				kept = append(kept, a)
			}
		}
	}
	changed := len(records) != len(kept)
	var add []string
	links(item, func(addr string) {
		if !seen[addr] {
			seen[addr] = true
			add = append(add, addr)
		}
	})
	for _, addr := range add {
		u, err := url.Parse(addr)
		if err != nil || u.User != nil {
			return errUnsafe
		}
		if u.Host == "github.com" && !strings.HasPrefix(u.Path, "/user-attachments/") && !strings.HasPrefix(strings.ToLower(u.Path), "/"+strings.ToLower(e.fullName)+"/") {
			continue
		}
		name := filepath.Base(u.Path)
		if strings.HasSuffix(name, ".temp") || strings.HasSuffix(name, ".partial") || strings.HasSuffix(name, ".json") {
			name += ".bin"
		}
		if len(name) > 160 || !valid(name) || strings.HasPrefix(name, ".write-") {
			name = "attachment.bin"
		}
		dst := filepath.Join(dir, name)
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			name = fmt.Sprintf("%x-%s", sha256.Sum256([]byte(addr)), name)
			dst = filepath.Join(dir, name)
		}
		size, _, err := e.download(ctx, addr, dst, -1, "")
		if errors.Is(err, ErrNotFound) && strings.HasPrefix(addr, "https://github.com/user-attachments/assets/") {
			size, err = e.privateImage(ctx, addr, dst)
		}
		if err != nil {
			return fmt.Errorf("attachment: %w", err)
		}
		changed = true
		kept = append(kept, object{"url": addr, "saved_as": name, "size_bytes": size, "success": true, "downloaded_at": core.Now()})
	}
	if changed {
		return core.WriteJSON(path, object{"item_number": id, "item_type": kind, "issue_number": id, "issue_type": kind, "repository": e.fullName, "manifest_updated_at": core.Now(), "attachments": kept})
	}
	return nil
}

// Fine-grained PATs may need GitHub's rendered image URL for private attachments.
var signedImage = regexp.MustCompile(`src="(https://private-user-images\.githubusercontent\.com/[^"\s]+)"`)

func (e *exporter) privateImage(ctx context.Context, addr, dst string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(1, e.cfg.HTTPTimeoutSeconds))*time.Second)
	defer cancel()
	body := object{"context": e.fullName, "mode": "gfm", "text": "![image](" + addr + ")"}
	response, err := e.request(ctx, "POST", api+"/markdown", body, "application/vnd.github+json")
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	rendered, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	match := signedImage.FindSubmatch(rendered)
	if len(match) != 2 {
		return 0, ErrNotFound
	}
	n, _, err := e.download(ctx, html.UnescapeString(string(match[1])), dst, -1, "")
	return n, err
}
