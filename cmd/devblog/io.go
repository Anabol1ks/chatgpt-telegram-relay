package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"golang.org/x/oauth2/google"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type M = map[string]any

var sheet, tg string
var client *http.Client
var raw = &http.Client{Timeout: 42 * time.Second}

func call(c *http.Client, method, path string, v, out any) error {
	b, _ := json.Marshal(v)
	if v == nil {
		b = nil
	}
	req, e := http.NewRequest(method, path, bytes.NewReader(b))
	if e != nil {
		return fmt.Errorf("invalid endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	r, e := c.Do(req)
	if e != nil {
		return fmt.Errorf("network error")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", r.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(r.Body).Decode(out)
	}
	return nil
}
func telegram(method string, v, out any) error {
	r := struct {
		OK     bool
		Result json.RawMessage
	}{}
	if e := call(raw, "POST", tg+method, v, &r); e != nil {
		return e
	}
	if !r.OK {
		return fmt.Errorf("telegram rejected request")
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}
func rows(tab string) ([][]string, error) {
	var r struct{ Values [][]string }
	e := call(client, "GET", sheet+"/values/"+url.PathEscape(tab), nil, &r)
	return r.Values, e
}
func cell(r []string, k int) string {
	if k < len(r) {
		return r[k]
	}
	return ""
}
func put(span string, values ...string) error {
	return call(client, "PUT", sheet+"/values/"+url.PathEscape(span)+"?valueInputOption=RAW", M{"values": [][]string{values}}, nil)
}
func now() string { return time.Now().UTC().Add(3 * time.Hour).Format("2006-01-02 15:04:05") }
func appendText(id int, vs ...string) M {
	cells := []M{}
	for _, s := range vs {
		cells = append(cells, M{"userEnteredValue": M{"stringValue": s}})
	}
	return M{"appendCells": M{"sheetId": id, "rows": []M{{"values": cells}}, "fields": "userEnteredValue"}}
}
func commit(n int, state []string, event []string) error {
	x := appendText(0, state...)["appendCells"].(M)
	update := M{"updateCells": M{"start": M{"sheetId": 0, "rowIndex": n - 1, "columnIndex": 10}, "rows": x["rows"], "fields": "userEnteredValue"}}
	return call(client, "POST", sheet+":batchUpdate", M{"requests": []M{update, appendText(1, event...)}}, nil)
}
func main() {
	if len(os.Args) > 1 && os.Args[1] == "--authorize-voice-drive" {
		if err := authorizeVoiceDrive(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx := context.Background()
	key, e := os.ReadFile(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	if e != nil {
		log.Fatal("missing service credentials")
	}
	cfg, e := google.JWTConfigFromJSON(key, "https://www.googleapis.com/auth/spreadsheets")
	if e != nil {
		log.Fatal("service config")
	}
	client = cfg.Client(ctx)
	client.Timeout = 12 * time.Second
	sheet = "https://sheets.googleapis.com/v4/spreadsheets/" + os.Getenv("SHEET_ID")
	rs, e := rows("Findings!A1:Q1")
	if e != nil || len(rs) != 1 || cell(rs[0], 0) != "ID" || cell(rs[0], 16) != "Предыдущее состояние" {
		log.Fatal("sheet check failed ", e)
	}
	if os.Getenv("CHECK") == "1" {
		if e = put("Runs!A2:G2", now(), "Проверка", "0", "0", "0", "Подключено", "FirstVDS → Google Sheets"); e != nil {
			log.Fatal(e)
		}
		log.Print("sheet read/write OK")
		return
	}
	cfgBytes, err := os.ReadFile(os.Getenv("CREDENTIALS_DIRECTORY") + "/telegram")
	if err != nil {
		log.Fatal("telegram credential unavailable")
	}
	token := ""
	for _, line := range strings.Split(strings.TrimPrefix(string(cfgBytes), "\uFEFF"), "\n") {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch name {
		case "TELEGRAM_BOT_TOKEN":
			token = value
		case "TELEGRAM_CHAT_ID":
			owner = value
		}
	}
	if token == "" || owner == "" {
		log.Fatal("telegram configuration missing")
	}
	tg = "https://api.telegram.org/bot" + token + "/"
	var hook struct{ URL string }
	if e = telegram("getWebhookInfo", M{}, &hook); e != nil || hook.URL != "" {
		log.Fatal("webhook active or unavailable ", e)
	}
	// Voice ingress is optional and cannot prevent the existing DevBlog worker
	// from starting when the feature is not configured.
	if os.Getenv("NOTES_TELEGRAM_ENABLED") == "1" {
		voiceEnabled = true
		go func() {
			var last time.Time
			for msg := range voiceUnavailable {
				if time.Since(last) < 5*time.Minute {
					continue
				}
				last = time.Now()
				_ = telegram("sendMessage", M{"chat_id": owner, "text": msg}, nil)
			}
		}()
		inbox, err := configureVoiceInbox(ctx, token)
		if err != nil {
			log.Print("voice ingress spool unavailable")
		} else {
			voiceInbox = inbox
			go inbox.run(ctx)
		}
	}
	log.Print("DevBlog ready")
	run()
}
