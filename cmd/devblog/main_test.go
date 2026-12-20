package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestThreeCards(t *testing.T) {
	owner = "77"
	rs := [][]string{}
	for i := 1; i <= 3; i++ {
		rs = append(rs, []string{fmt.Sprint(i), "", "ИИ", "Материал", "описание", "https://example.org", "92", "", "sent", fmt.Sprint(i + 100)})
	}
	var mu sync.Mutex
	edits := []int{}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req M
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case r.Method == "GET":
			json.NewEncoder(w).Encode(M{"values": rs})
			return
		case strings.Contains(r.URL.Path, "batchUpdate"):
			writes++
			v := req["requests"].([]any)[0].(M)["updateCells"].(M)
			i := int(v["start"].(M)["rowIndex"].(float64)) - 1
			row := rs[i][:10]
			for _, x := range v["rows"].([]any)[0].(M)["values"].([]any) {
				row = append(row, x.(M)["userEnteredValue"].(M)["stringValue"].(string))
			}
			rs[i] = row
		case strings.HasSuffix(r.URL.Path, "editMessageReplyMarkup"):
			edits = append(edits, int(req["message_id"].(float64)))
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()
	tg = server.URL + "/"
	sheet = server.URL + "/sheet"
	client = server.Client()
	click := func(id int64, card, action, mid, uid int) {
		u := Update{ID: id}
		u.Q.ID = "cb"
		u.Q.From.ID = int64(uid)
		u.Q.Message.Chat.ID = 77
		u.Q.Message.ID = int64(mid)
		u.Q.Data = fmt.Sprintf("db:%d:%d", card, action)
		if e := handle(u); e != nil {
			t.Fatal(e)
		}
	}
	click(1, 1, 2, 101, 77)
	click(2, 2, 3, 102, 77)
	click(3, 3, 0, 103, 77)
	click(4, 1, 0, 101, 77)
	click(5, 1, 6, 101, 77)
	click(5, 1, 6, 101, 77)
	click(6, 2, 5, 103, 77)
	click(7, 3, 5, 103, 88)
	mu.Lock()
	defer mu.Unlock()
	if writes != 5 || fmt.Sprint(edits) != "[101 102 103 101 101 101]" || rs[0][11] != "1" || rs[0][10] != "" || rs[1][12] != "1" || rs[2][10] != "like" {
		t.Fatal(writes, edits, rs)
	}
}
