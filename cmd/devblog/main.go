package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var owner string
var valid = regexp.MustCompile("^[A-Za-z0-9_-]{1,36}$")
var choices = []string{"🔥 Интересно", "👎 Не моё", "🔖 Сохранить", "🧪 Попробовать", "👀 Уже видел", "✅ Опубликовано", "↩ Отменить"}

func flags(r []string) []string {
	a := make([]string, 5)
	for k := range a {
		a[k] = cell(r, 10+k)
	}
	return a
}
func change(r []string, action int, event string) []string {
	a := flags(r)
	before, _ := json.Marshal(a)
	if action == 6 {
		var prev []string
		if json.Unmarshal([]byte(cell(r, 16)), &prev) == nil && len(prev) == 5 {
			a = prev
		}
	} else if action < 2 {
		a[0] = []string{"like", "dislike"}[action]
	} else {
		a[action-1] = "1"
	}
	return append(a, event, string(before))
}
func keyboard(r []string) M {
	keys := [][]M{{{"text": "Открыть источник ↗", "url": r[5]}}}
	a := flags(r)
	for i, label := range choices {
		if i%2 == 0 {
			keys = append(keys, []M{})
		}
		if i == 0 && a[0] == "like" || i == 1 && a[0] == "dislike" || i >= 2 && i < 6 && a[i-1] == "1" {
			label = "✓ " + label
		}
		k := len(keys) - 1
		keys[k] = append(keys[k], M{"text": label, "callback_data": fmt.Sprintf("db:%s:%d", r[0], i)})
	}
	return M{"inline_keyboard": keys}
}

type Message struct {
	ID   int64 `json:"message_id"`
	Date int64 `json:"date"`
	Chat struct {
		ID   int64
		Type string
	}
	From struct {
		ID    int64
		IsBot bool `json:"is_bot"`
	}
	Text  string
	Voice *VoiceMessage `json:"voice"`
}
type Callback struct {
	ID, Data string
	From     struct{ ID int64 }
	Message  Message
}
type Update struct {
	ID      int64    `json:"update_id"`
	Q       Callback `json:"callback_query"`
	Message Message
}

func lookup(rs [][]string, q Callback) (int, int) {
	p := strings.Split(q.Data, ":")
	if len(p) != 3 || p[0] != "db" || !valid.MatchString(p[1]) || fmt.Sprint(q.From.ID) != owner || fmt.Sprint(q.Message.Chat.ID) != owner || q.Message.ID <= 0 {
		return -1, -1
	}
	a, e := strconv.Atoi(p[2])
	if e != nil || a < 0 || a >= len(choices) {
		return -1, -1
	}
	for i, r := range rs {
		if len(r) >= 10 && r[0] == p[1] && r[9] == fmt.Sprint(q.Message.ID) && r[8] == "sent" {
			return i, a
		}
	}
	return -1, -1
}
func handle(u Update) error {
	q := u.Q
	if q.ID == "" {
		if voiceEnabled && u.Message.Voice != nil {
			if voiceInbox != nil {
				err := voiceInbox.accept(u.Message, owner)
				if err != nil {
					select {
					case voiceUnavailable <- "Не удалось записать голосовую заметку на диск. Сообщение остаётся на повтор; не отправляйте его заново.":
					default:
					}
					return errors.New("voice spool write failed; Telegram offset retained")
				}
				return nil
			}
			if isOwnerPrivate(u.Message, owner) {
				select {
				case voiceUnavailable <- "Запись не принята: хранилище заметок недоступно. Повторите позже.":
				default:
				}
			}
			return nil
		}
		if fmt.Sprint(u.Message.Chat.ID) == owner {
			return menu(u.Message.Text)
		}
		return nil
	}
	if !strings.HasPrefix(q.Data, "db:") {
		return nil
	}
	answer := func(s string) { _ = telegram("answerCallbackQuery", M{"callback_query_id": q.ID, "text": s}, nil) }
	if fmt.Sprint(q.From.ID) != owner {
		answer("Нет доступа")
		return nil
	}
	rs, e := rows("Findings!A2:Q")
	if e != nil {
		return e
	}
	i, a := lookup(rs, q)
	if i < 0 {
		answer("Карточка недоступна")
		return nil
	}
	r := rs[i]
	id := fmt.Sprint(u.ID)
	if cell(r, 15) != id {
		state := change(r, a, id)
		if e = commit(i+2, state, []string{id, now(), r[0], choices[a], strings.Join(state[:5], "|"), r[9]}); e != nil {
			return e
		}
		r = append(r[:10], state...)
	}
	answer("Записано")
	if e = telegram("editMessageReplyMarkup", M{"chat_id": owner, "message_id": q.Message.ID, "reply_markup": keyboard(r)}, nil); e != nil {
		log.Print("keyboard refresh: ", e)
	}
	return nil
}
func dispatch() error {
	rs, e := rows("Findings!A2:Q")
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for i, r := range rs {
		if len(r) < 9 {
			continue
		}
		dup := seen[r[0]]
		seen[r[0]] = true
		if r[8] != "ready" {
			continue
		}
		span := fmt.Sprintf("Findings!I%d:J%d", i+2, i+2)
		link, err := url.Parse(r[5])
		msg := "🗞 " + r[3] + "\n" + r[2] + " · " + r[6] + "/100\n\n" + r[4]
		if r[7] != "" {
			msg += "\n\n🧪 Идея эксперимента\n" + r[7]
		}
		if dup || !valid.MatchString(r[0]) || err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil || r[3] == "" || len([]rune(msg)) > 3900 {
			if e = put(span, "invalid", ""); e != nil {
				return e
			}
			continue
		}
		if e = put(span, "pending", ""); e != nil {
			return e
		}
		var sent Message
		e = telegram("sendMessage", M{"chat_id": owner, "text": msg, "reply_markup": keyboard(r), "disable_web_page_preview": true}, &sent)
		if e != nil || sent.ID <= 0 {
			log.Print("delivery uncertain ", e)
			return put(span, "uncertain", "")
		}
		if e = put(span, "sent", fmt.Sprint(sent.ID)); e != nil {
			return e
		}
		time.Sleep(time.Second)
	}
	return nil
}
func menu(cmd string) error {
	k, ok := map[string]int{"/saved": 11, "/experiments": 12, "/published": 14, "/history": 0, "/stats": -1, "/preferences": -2, "/devblog": -3}[cmd]
	if !ok {
		return nil
	}
	lines := []string{"🗞 DevBlog"}
	rs, e := rows("Findings!A2:Q")
	if e != nil {
		return e
	}
	counts := map[string][3]int{}
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		if cell(r, 8) != "sent" {
			continue
		}
		c := counts[r[2]]
		c[0]++
		if cell(r, 10) == "like" {
			c[1]++
		}
		if cell(r, 10) == "dislike" {
			c[2]++
		}
		counts[r[2]] = c
		if k >= 0 && (k == 0 || cell(r, k) == "1") && len(lines) <= 10 {
			line := r[3] + "\n" + r[5]
			if k == 12 {
				line += "\n" + r[7]
			}
			lines = append(lines, line)
		}
	}
	if k == -3 {
		lines = append(lines, "/saved · Сохранённое\n/experiments · Эксперименты\n/published · Публикации\n/history · История\n/stats · Статистика\n/preferences · Оценки")
	}
	if k == -1 || k == -2 {
		for name, c := range counts {
			lines = append(lines, fmt.Sprintf("%s · %d   🔥 %d   👎 %d", name, c[0], c[1], c[2]))
		}
	}
	if len(lines) == 1 {
		lines = append(lines, "Пока пусто")
	}
	s := []rune(strings.Join(lines, "\n\n"))
	if len(s) > 4000 {
		s = s[:4000]
	}
	if err := telegram("sendMessage", M{"chat_id": owner, "text": string(s), "disable_web_page_preview": true}, nil); err != nil {
		log.Print(err)
	}
	return nil
}
func run() {
	var offset int64
	b, _ := os.ReadFile("offset")
	offset, _ = strconv.ParseInt(string(b), 10, 64)
	for {
		var updates []Update
		e := telegram("getUpdates", M{"offset": offset, "timeout": 15, "allowed_updates": []string{"callback_query", "message"}}, &updates)
		if e != nil {
			if e.Error() == "HTTP 409" {
				log.Fatal("other consumer")
			}
			log.Print(e)
			time.Sleep(10 * time.Second)
			continue
		}
		for _, u := range updates {
			if err := handle(u); err != nil {
				log.Print(err)
				time.Sleep(5 * time.Second)
				break
			}
			offset = u.ID + 1
			if err := atomicSpoolWrite("offset", []byte(fmt.Sprint(offset))); err != nil {
				log.Fatal("Telegram offset persistence failed")
			}
		}
		if err := dispatch(); err != nil {
			log.Print("queue ", err)
		}
	}
}
