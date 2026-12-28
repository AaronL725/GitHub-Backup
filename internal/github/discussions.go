package github

import (
	"context"
	"errors"
	"path/filepath"
)

const (
	discussionList = `query($owner:String!,$name:String!,$cursor:String){repository(owner:$owner,name:$name){discussions(first:100,after:$cursor,orderBy:{field:UPDATED_AT,direction:DESC}){nodes{number updatedAt} pageInfo{hasNextPage endCursor}}}}`
	commentFields  = `fragment Comment on DiscussionComment {
   author{...ActorFields} authorAssociation body bodyHTML bodyText createdAt createdViaEmail databaseId deletedAt editor{...ActorFields} id includesCreatedEdit isAnswer isMinimized lastEditedAt minimizedReason publishedAt reactionGroups{content reactors{totalCount}} replyTo{id databaseId url} resourcePath updatedAt upvoteCount url
 } fragment ActorFields on Actor {avatarUrl login resourcePath url}`
	discussionQuery = `query($owner:String!,$name:String!,$number:Int!,$cursor:String){repository(owner:$owner,name:$name){discussion(number:$number){
   activeLockReason answer{id databaseId url} answerChosenAt answerChosenBy{...ActorFields} author{...ActorFields} authorAssociation body bodyHTML bodyText
   category{createdAt description emoji emojiHTML id isAnswerable name slug updatedAt} closed closedAt createdAt createdViaEmail databaseId editor{...ActorFields} id includesCreatedEdit isAnswered labels(first:100){totalCount nodes{id name color description}} lastEditedAt locked number poll{id question totalVoteCount options(first:100){totalCount nodes{id option totalVoteCount}}} publishedAt reactionGroups{content reactors{totalCount}} resourcePath stateReason title updatedAt upvoteCount url
   comments(first:25,after:$cursor){totalCount nodes{...Comment replies(first:25){totalCount nodes{...Comment} pageInfo{hasNextPage endCursor}}} pageInfo{hasNextPage endCursor}}
 }}}` + commentFields
	moreReplies = `query($id:ID!,$cursor:String){node(id:$id){... on DiscussionComment{replies(first:100,after:$cursor){totalCount nodes{...Comment} pageInfo{hasNextPage endCursor}}}}}` + commentFields
)

var errGraph = errors.New("incomplete GitHub GraphQL data")

func obj(v any) object { o, _ := v.(object); return o }
func (e *exporter) graph(ctx context.Context, query string, vars object) (object, error) {
	var result struct {
		Data   object
		Errors []object
	}
	if err := e.json(ctx, "POST", "/graphql", object{"query": query, "variables": vars}, &result); err != nil {
		return nil, err
	}
	if len(result.Errors) != 0 || result.Data == nil {
		return nil, errGraph
	}
	return result.Data, nil
}
func connection(v any, prev string) ([]object, string, error) {
	page := obj(v)
	nodes, ok := page["nodes"].([]any)
	info := obj(page["pageInfo"])
	if !ok || info == nil {
		return nil, "", errGraph
	}
	out := make([]object, 0, len(nodes))
	for _, raw := range nodes {
		if obj(raw) == nil {
			return nil, "", errGraph
		}
		out = append(out, obj(raw))
	}
	if info["hasNextPage"] == false {
		return out, "", nil
	}
	cursor := asString(info["endCursor"])
	if cursor == "" || cursor == prev {
		return nil, "", errGraph
	}
	return out, cursor, nil
}
func (e *exporter) discussions(ctx context.Context, owner, name string) error {
	dir := filepath.Join(e.dir, "discussions")
	since := e.previous(dir)
	var cursor string
	for {
		vars := object{"owner": owner, "name": name}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		data, err := e.graph(ctx, discussionList, vars)
		if err != nil {
			return err
		}
		nodes, next, err := connection(obj(data["repository"])["discussions"], cursor)
		if err != nil {
			return err
		}
		for _, summary := range nodes {
			if updated := asString(summary["updatedAt"]); updated != "" && updated < since {
				return e.checkpoint(dir)
			}
			id, err := positive(summary["number"])
			if err != nil {
				return err
			}
			item, err := e.detail(ctx, object{"owner": owner, "name": name, "number": id})
			if err != nil {
				return err
			}
			if err := e.save(ctx, dir, "discussions", id, item); err != nil {
				return err
			}
		}
		if next == "" {
			return e.checkpoint(dir)
		}
		cursor = next
	}
}
func (e *exporter) detail(ctx context.Context, vars object) (object, error) {
	comments := []object{}
	for {
		data, err := e.graph(ctx, discussionQuery, vars)
		if err != nil {
			return nil, err
		}
		item := obj(obj(data["repository"])["discussion"])
		nodes, next, err := connection(item["comments"], asString(vars["cursor"]))
		if err != nil {
			return nil, err
		}
		for _, comment := range nodes {
			replies, cursor, err := connection(comment["replies"], "")
			if err != nil {
				return nil, err
			}
			for cursor != "" {
				page, err := e.graph(ctx, moreReplies, object{"id": comment["id"], "cursor": cursor})
				if err != nil {
					return nil, err
				}
				more, moreCursor, err := connection(obj(page["node"])["replies"], cursor)
				if err != nil {
					return nil, err
				}
				replies = append(replies, more...)
				cursor = moreCursor
			}
			delete(comment, "replies")
			comment["reply_data"] = replies
			comment["reply_count"] = len(replies)
			comments = append(comments, comment)
		}
		if next == "" {
			delete(item, "comments")
			item["comment_count"] = len(comments)
			item["comment_data"] = comments
			return item, nil
		}
		vars["cursor"] = next
	}
}
