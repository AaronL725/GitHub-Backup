package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AaronL725/GitHub-Backup/internal/core"
)

type message struct {
	ID   int64 `json:"message_id"`
	Text string
	From struct{ ID int64 }
	Chat struct {
		ID   int64
		Type string
	}
	Photo json.RawMessage
}
type update struct {
	ID       int64 `json:"update_id"`
	Message  message
	Callback *struct {
		ID, Data string
		From     struct{ ID int64 }
		Message  message
	} `json:"callback_query"`
}

type button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func keyboard(page, pages int) [][]button {
	menu := [][]button{
		{{"状态", "view:status"}, {"问题", "view:errors"}},
		{{"手动备份", "run:backup"}, {"归档校验", "run:verify"}},
		{{"帮助", "view:help"}, {"恢复说明", "view:restore"}},
	}
	if pages > 1 {
		nav := []button{{"上一页", fmt.Sprintf("view:repos:%d", max(page-1, 0))}, {"下一页", fmt.Sprintf("view:repos:%d", min(page+1, pages-1))}}
		menu = append([][]button{nav}, menu...)
	}
	return menu
}

type apiError struct{ code, retry int }

func (e apiError) Error() string {
	if e.code == 0 {
		return "telegram unavailable"
	}
	return fmt.Sprintf("telegram error %d", e.code)
}

// Never propagate net/http errors or Telegram descriptions: both can expose the token.
func (b *bot) call(ctx context.Context, method string, args map[string]any, out any) error {
	data, err := json.Marshal(args)
	if err != nil {
		return apiError{}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", b.endpoint+method, bytes.NewReader(data))
	if err != nil {
		return apiError{}
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := b.client.Do(req)
	if err != nil {
		return apiError{}
	}
	defer res.Body.Close()
	var envelope struct {
		OK          bool
		Result      json.RawMessage
		Description string
		Code        int `json:"error_code"`
		Parameters  struct {
			Retry int `json:"retry_after"`
		}
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&envelope); err != nil {
		return apiError{}
	}
	if !envelope.OK || res.StatusCode != 200 {
		if envelope.Code == 400 && method == "editMessageText" && strings.Contains(envelope.Description, "message is not modified") {
			return nil
		}
		return apiError{envelope.Code, envelope.Parameters.Retry}
	}
	if out != nil && json.Unmarshal(envelope.Result, out) != nil {
		return apiError{}
	}
	return nil
}
func (b *bot) register(ctx context.Context) error {
	return b.call(ctx, "setMyCommands", map[string]any{
		"scope": map[string]any{"type": "chat", "chat_id": b.c.TelegramUserID},
		"commands": []map[string]string{
			{"command": "status", "description": "查看备份状态"},
			{"command": "errors", "description": "查看当前问题"},
			{"command": "backup", "description": "提交增量备份"},
			{"command": "verify", "description": "提交归档校验"},
			{"command": "help", "description": "使用帮助"},
			{"command": "restore", "description": "恢复说明"},
		},
	}, nil)
}
func (b *bot) reply(ctx context.Context, kind string, edit int64, body string, menu [][]button) error {
	args := map[string]any{
		"chat_id": b.c.TelegramUserID, "text": body, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
		"reply_markup":         map[string]any{"inline_keyboard": menu},
	}
	method := "sendMessage"
	if edit != 0 {
		method = "editMessageText"
		args["message_id"] = edit
	} else {
		args["protect_content"] = true
	}
	var sent struct {
		ID int64 `json:"message_id"`
	}
	err := b.call(ctx, method, args, &sent)
	status := "sent"
	var failure any
	if err != nil {
		status = "failed"
		failure = err.Error()
	}
	_, auditErr := b.db.Exec("INSERT INTO notification_audit(created,kind,status,error,message_id) VALUES (?,?,?,?,nullif(?,0))", core.Now(), kind, status, failure, sent.ID)
	if auditErr != nil {
		log.Print("Telegram audit unavailable")
	}
	return err
}
func (b *bot) dispatch(ctx context.Context, u update) error {
	owner := b.c.TelegramUserID
	m, user := u.Message, u.Message.From.ID
	cb := u.Callback
	if cb != nil {
		m, user = cb.Message, cb.From.ID
	}
	allowed := owner > 0 && user == owner && m.Chat.ID == owner && m.Chat.Type == "private"
	if cb != nil {
		args := map[string]any{"callback_query_id": cb.ID}
		if !allowed {
			args["text"] = "无权访问"
		}
		// Expired callback acknowledgements must not discard an explicit action.
		_ = b.call(ctx, "answerCallbackQuery", args, nil)
	}
	if !allowed {
		return nil
	}
	var action, run string
	var edit int64
	page, pages := 0, 0
	key := "update:" + strconv.FormatInt(u.ID, 10)
	if cb != nil {
		if len(cb.Data) > 64 || cb.ID == "" {
			return nil
		}
		if len(m.Photo) == 0 {
			edit = m.ID
		}
		parts := strings.Split(cb.Data, ":")
		if len(parts) == 2 && parts[0] == "run" {
			run = parts[1]
			key = "callback:" + cb.ID
		} else if len(parts) >= 2 && parts[0] == "view" {
			action = parts[1]
			if len(parts) == 3 {
				page, _ = strconv.Atoi(parts[2])
			}
		} else {
			return nil
		}
	} else {
		if !strings.HasPrefix(m.Text, "/") {
			return nil
		}
		action, _, _ = strings.Cut(strings.Fields(m.Text)[0][1:], "@")
		if action == "backup" || action == "verify" || action == "drill" {
			run = action
		}
	}
	var text string
	var err error
	switch {
	case run != "":
		if jobs[run] == nil {
			return nil
		}
		id, newJob, err := b.db.enqueue(run, key)
		switch {
		case errors.Is(err, errFull):
			text = "队列已满，请稍后重试。"
		case err != nil:
			return err
		default:
			text = labels[run] + "已提交"
			if !newJob {
				text = labels[run] + "已受理，无需重复提交"
			}
			text += "\n编号 <code>" + id + "</code>\n/history 查看结果"
		}
	case action == "help":
		text = help
	case action == "restore":
		text = restore
	case action == "history":
		text, err = b.history()
	case action == "start" || action == "status" || action == "dashboard" || action == "errors" || action == "problems" || action == "repos":
		var v view
		v, _, err = b.snapshot(time.Now())
		switch action {
		case "errors", "problems":
			text = problems(v.issues(), false)
		case "repos":
			text, page, pages = repoPage(v, b.c.TelegramShowRepoNames, page)
		default:
			text = b.status(v)
		}
	default:
		return nil
	}
	if err != nil {
		text = "暂时无法读取本地记录，请检查工作盘。"
	}
	return b.reply(ctx, "reply", edit, text, keyboard(page, pages))
}
