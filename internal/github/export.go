package github

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type exporter struct {
	*Client
	full                bool
	base, dir, fullName string
	now                 time.Time
}

func (c *Client) Export(ctx context.Context, repo object, root string, full bool, sink ReleaseSink) error {
	fullName := asString(repo["full_name"])
	owner, name, _ := strings.Cut(fullName, "/")
	if !valid(owner) || !valid(name) || name != repo["name"] || !strings.EqualFold(owner, c.cfg.SourceOwner) || c.writable {
		return errors.New("invalid source repository")
	}
	if err := RecoverRename(root); err != nil {
		return err
	}
	output := filepath.Join(root, "export")
	if err := prepare(output, name); err != nil {
		return err
	}
	ex := exporter{c, full, "/repos/" + fullName, filepath.Join(output, "repositories", name), fullName, time.Now().UTC()}
	if repo["has_issues"] != false {
		for _, resource := range []string{"labels", "milestones"} {
			path := ex.base + "/" + resource
			if resource == "milestones" {
				path += "?state=all"
			}
			list, err := c.Pages(ctx, path)
			if err != nil {
				return err
			}
			if resource == "milestones" {
				for _, item := range list {
					id, err := positive(item["number"])
					if err != nil {
						return err
					}
					if err = core.WriteJSON(filepath.Join(ex.dir, resource, fmt.Sprintf("%d.json", id)), item); err != nil {
						return err
					}
				}
				continue
			}
			if err = core.WriteJSON(filepath.Join(ex.dir, resource, resource+".json"), list); err != nil {
				return err
			}
		}
		if err := ex.items(ctx, "issues"); err != nil {
			return fmt.Errorf("issues: %w", err)
		}
	}
	if err := ex.items(ctx, "pulls"); err != nil {
		return fmt.Errorf("pulls: %w", err)
	}
	if repo["has_discussions"] == true {
		if err := ex.discussions(ctx, owner, name); err != nil {
			return fmt.Errorf("discussions: %w", err)
		}
	}
	if _, err := ValidateMetadata(output); err != nil {
		return err
	}
	return c.releases(ctx, ex.base, filepath.Join(root, "releases"), sink)
}
func prepare(output, name string) error {
	if err := os.MkdirAll(output, 0700); err != nil {
		return err
	}
	if err := filepath.WalkDir(filepath.Dir(output), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errUnsafe
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(output, "checksums.json")); err == nil {
		if err := VerifyChecksums(output); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	repos := filepath.Join(output, "repositories")
	dirs, err := os.ReadDir(repos)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(dirs) > 1 {
		return errors.New("ambiguous metadata directories")
	}
	if len(dirs) == 1 && dirs[0].Name() != name {
		return os.Rename(filepath.Join(repos, dirs[0].Name()), filepath.Join(repos, name))
	}
	return nil
}
func (e *exporter) previous(dir string) string {
	if !e.full {
		if data, err := os.ReadFile(filepath.Join(dir, "last_update")); err == nil {
			if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data))); err == nil && ts.Before(e.now) {
				return ts.Add(-time.Minute).UTC().Format(time.RFC3339)
			}
		}
	}
	return ""
}
func (e *exporter) checkpoint(dir string) error {
	return core.WriteFile(filepath.Join(dir, "last_update"), []byte(e.now.Format(time.RFC3339)))
}
func (e *exporter) items(ctx context.Context, kind string) error {
	dir := filepath.Join(e.dir, kind)
	since := e.previous(dir)
	path := e.base + "/" + kind + "?state=all"
	if kind == "issues" && since != "" {
		path += "&since=" + since
	}
	seen := false
	err := e.each(ctx, path, func(page []object) error {
		seen = true
		for _, item := range page {
			if kind == "issues" && item["pull_request"] != nil {
				continue
			}
			id, err := positive(item["number"])
			if err != nil {
				return err
			}
			target := filepath.Join(dir, fmt.Sprintf("%d.json", id))
			issue := fmt.Sprintf("%s/issues/%d/", e.base, id)
			var endpoints []string
			if kind == "pulls" {
				pull := fmt.Sprintf("%s/pulls/%d", e.base, id)
				// Open pull reviews can change independently. Daily full runs also cover closed pulls.
				if updated := asString(item["updated_at"]); updated != "" && updated < since {
					var old object
					if err := core.ReadJSON(target, &old); err == nil && old["review_data"] != nil {
						if item["state"] == "closed" && old["state"] == "closed" && old["updated_at"] == updated {
							continue
						}
						item = old
						endpoints = []string{"review_data", pull + "/reviews"}
					}
				}
				if endpoints == nil {
					item, err = e.Get(ctx, pull)
					if err != nil {
						return err
					}
					endpoints = []string{"comment_regular_data", issue + "comments", "comment_data", pull + "/comments", "review_data", pull + "/reviews", "commit_data", pull + "/commits"}
				}
			} else {
				endpoints = []string{"comment_data", issue + "comments", "event_data", issue + "events", "timeline_data", issue + "timeline"}
			}
			for i := 0; i < len(endpoints); i += 2 {
				item[endpoints[i]], err = e.Pages(ctx, endpoints[i+1])
				if err != nil {
					return err
				}
			}
			if timeline, ok := item["timeline_data"].([]object); ok {
				item["timeline_data"] = eventsOnly(timeline)
			}
			if err := e.save(ctx, dir, kind, id, item); err != nil {
				return err
			}
		}
		return nil
	})
	if kind == "pulls" && !seen && errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if kind == "issues" && since != "" {
		if err := e.refreshCrossRefs(ctx, dir); err != nil {
			return err
		}
	}
	return e.checkpoint(dir)
}
func (e *exporter) save(ctx context.Context, dir, kind string, id int64, item object) error {
	if err := e.attachments(ctx, dir, strings.TrimSuffix(kind, "s"), id, item); err != nil {
		return err
	}
	return core.WriteJSON(filepath.Join(dir, fmt.Sprintf("%d.json", id)), item)
}

// Comments have their own collection. Keep only the timeline's non-comment events.
func eventsOnly(timeline []object) []object {
	return slices.DeleteFunc(timeline, func(v object) bool { return v["event"] == "commented" })
}

// Cross-references can be added to old issues without changing updated_at.
const crossRefs = `query($owner:String!,$name:String!,$cursor:String){
 repository(owner:$owner,name:$name){issues(first:100,after:$cursor){
  nodes{number timelineItems(last:1,itemTypes:[CROSS_REFERENCED_EVENT]){totalCount nodes{... on CrossReferencedEvent{createdAt}}}}
  pageInfo{hasNextPage endCursor}
 }}
}`

func (e *exporter) refreshCrossRefs(ctx context.Context, dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		return err
	}
	owner, name, _ := strings.Cut(e.fullName, "/")
	vars := object{"owner": owner, "name": name}
	for {
		data, err := e.graph(ctx, crossRefs, vars)
		if err != nil {
			return err
		}
		issues, next, err := connection(obj(data["repository"])["issues"], asString(vars["cursor"]))
		if err != nil {
			return err
		}
		for _, issue := range issues {
			id, err := positive(issue["number"])
			if err != nil {
				return err
			}
			target := filepath.Join(dir, fmt.Sprintf("%d.json", id))
			var old object
			if err := core.ReadJSON(target, &old); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			var count int
			latest := ""
			events, _ := old["timeline_data"].([]any)
			for _, v := range events {
				if obj(v)["event"] == "cross-referenced" {
					count++
					latest = max(latest, asString(obj(v)["created_at"]))
				}
			}
			current := obj(issue["timelineItems"])
			nodes, ok := current["nodes"].([]any)
			if !ok || current["totalCount"] == nil {
				return errGraph
			}
			if fmt.Sprint(count) == fmt.Sprint(current["totalCount"]) && (count == 0 || len(nodes) > 0 && asString(obj(nodes[0])["createdAt"]) == latest) {
				continue
			}
			timeline, err := e.Pages(ctx, fmt.Sprintf("%s/issues/%d/timeline", e.base, id))
			if err != nil {
				return err
			}
			old["timeline_data"] = eventsOnly(timeline)
			if err = core.WriteJSON(target, old); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		vars["cursor"] = next
	}
}
