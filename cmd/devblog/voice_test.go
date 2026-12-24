package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testVoiceBytes() []byte {
	return []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00OpusHead\x01\x01abcdefgh")
}

func ownerVoice(chat, from, mid int64, kind string) Message {
	var m Message
	m.ID = mid
	m.Date = 1798113600
	m.Chat.ID = chat
	m.Chat.Type = kind
	m.From.ID = from
	m.Voice = &VoiceMessage{FileID: "opaque-recording", FileSize: int64(len(testVoiceBytes()))}
	return m
}

type fakeVoiceDrive struct {
	reservations int
	files        map[string][]byte
	failNoteOnce bool
}

func (d *fakeVoiceDrive) reserve(context.Context) (string, string, error) {
	d.reservations++
	return "audio-id-0001", "note-id-000001", nil
}
func (d *fakeVoiceDrive) ensure(_ context.Context, id, name, kind string, data []byte, captureID string) error {
	if strings.HasSuffix(name, ".md") && d.failNoteOnce {
		d.failNoteOnce = false
		return errors.New("simulated transient failure")
	}
	if old, ok := d.files[id]; ok {
		if !bytes.Equal(old, data) {
			return errors.New("duplicate with changed data")
		}
		return nil
	}
	d.files[id] = bytes.Clone(data)
	return nil
}
func readVoiceReceipt(t *testing.T, s *voiceSpool, id string) voiceReceipt {
	t.Helper()
	b, e := os.ReadFile(s.receiptPath(id))
	if e != nil {
		t.Fatal(e)
	}
	var r voiceReceipt
	if e = json.Unmarshal(b, &r); e != nil {
		t.Fatal(e)
	}
	return r
}

func TestVoiceOwnerAndDedupAfterRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "voice")
	d := &fakeVoiceDrive{files: map[string][]byte{}}
	downloads, notices := 0, 0
	download := func(context.Context, string) ([]byte, error) { downloads++; return testVoiceBytes(), nil }
	notify := func(string) { notices++ }
	s, err := newVoiceSpool(dir, d, download, notify)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []Message{ownerVoice(77, 88, 1, "private"), ownerVoice(77, 77, 2, "group"), ownerVoice(88, 77, 3, "private")} {
		if e := s.accept(m, "77"); e != nil {
			t.Fatal(e)
		}
	}
	bot := ownerVoice(77, 77, 4, "private")
	bot.From.IsBot = true
	if e := s.accept(bot, "77"); e != nil {
		t.Fatal(e)
	}
	if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
		t.Fatal("unauthorized messages accepted")
	}
	m := ownerVoice(77, 77, 5, "private")
	if err = s.accept(m, "77"); err != nil {
		t.Fatal(err)
	}
	if err = s.accept(m, "77"); err != nil {
		t.Fatal(err)
	}
	id := voiceID(77, 5)
	if r := readVoiceReceipt(t, s, id); r.State != "pending" {
		t.Fatal(r.State)
	}
	if s, err = newVoiceSpool(dir, d, download, notify); err != nil {
		t.Fatal(err)
	}
	s.drain(context.Background(), time.Now())
	if r := readVoiceReceipt(t, s, id); r.State != "done" || r.FileID != "" {
		t.Fatal(r.State)
	}
	if err = s.accept(m, "77"); err != nil {
		t.Fatal(err)
	}
	s.drain(context.Background(), time.Now())
	if downloads != 1 || d.reservations != 1 || len(d.files) != 2 || notices != 1 {
		t.Fatal(downloads, d.reservations, len(d.files), notices)
	}
	md := string(d.files["note-id-000001"])
	if !strings.Contains(md, "source: telegram") || !strings.Contains(md, "status: awaiting_transcription") || !strings.Contains(md, "./"+id+".ogg") {
		t.Fatal(md)
	}
	if _, err = os.Stat(s.audioPath(id)); !os.IsNotExist(err) {
		t.Fatal("raw spool retained after verified upload")
	}
}

func TestVoicePartialRetryDoesNotDuplicate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "voice")
	d := &fakeVoiceDrive{files: map[string][]byte{}, failNoteOnce: true}
	downloads, notices := 0, 0
	download := func(context.Context, string) ([]byte, error) { downloads++; return testVoiceBytes(), nil }
	notify := func(string) { notices++ }
	s, e := newVoiceSpool(dir, d, download, notify)
	if e != nil {
		t.Fatal(e)
	}
	m := ownerVoice(77, 77, 8, "private")
	if e = s.accept(m, "77"); e != nil {
		t.Fatal(e)
	}
	id := voiceID(77, 8)
	now := time.Now()
	s.drain(context.Background(), now)
	r := readVoiceReceipt(t, s, id)
	if r.State != "pending" || r.AudioID == "" || r.NoteID == "" || len(d.files) != 1 || notices != 0 {
		t.Fatal(r.State, len(d.files), notices)
	}
	if s, e = newVoiceSpool(dir, d, download, notify); e != nil {
		t.Fatal(e)
	}
	s.drain(context.Background(), now)
	if len(d.files) != 1 {
		t.Fatal("retry before backoff")
	}
	s.drain(context.Background(), now.Add(time.Hour))
	if r = readVoiceReceipt(t, s, id); r.State != "done" {
		t.Fatal(r.State)
	}
	if downloads != 1 || d.reservations != 1 || len(d.files) != 2 || notices != 1 {
		t.Fatal(downloads, d.reservations, len(d.files), notices)
	}
}

func TestVoiceRejectsOversizeAndNonOpus(t *testing.T) {
	d := &fakeVoiceDrive{files: map[string][]byte{}}
	notices := 0
	s, e := newVoiceSpool(filepath.Join(t.TempDir(), "voice"), d, func(context.Context, string) ([]byte, error) {
		return []byte("not audio"), nil
	}, func(string) { notices++ })
	if e != nil {
		t.Fatal(e)
	}
	m := ownerVoice(77, 77, 5, "private")
	m.Voice.FileSize = maxVoiceBytes + 1
	if e = s.accept(m, "77"); e != nil {
		t.Fatal(e)
	}
	if e = s.accept(m, "77"); e != nil {
		t.Fatal(e)
	}
	m = ownerVoice(77, 77, 6, "private")
	if e = s.accept(m, "77"); e != nil {
		t.Fatal(e)
	}
	s.drain(context.Background(), time.Now())
	if d.reservations != 0 || len(d.files) != 0 || notices != 2 {
		t.Fatal(d.reservations, len(d.files), notices)
	}
	if r := readVoiceReceipt(t, s, voiceID(77, 6)); r.State != "rejected" {
		t.Fatal(r.State)
	}
}

func TestNotesDriveVerifyAndRecoverCreate(t *testing.T) {
	const folder = "inbox-id-00001"
	const root = "root-id-000001"
	const target = "audio-id-0001"
	const cid = "abcdef01-2345-4678-9012-aabbccddeeff"
	data := testVoiceBytes()
	validParent := true
	uploads := 0
	var stored notesDriveFile
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/files/"+folder {
			p := root
			if !validParent {
				p = "unrelated-parent"
			}
			f := notesDriveFile{ID: folder, Name: "03_ВХОДЯЩИЕ", MimeType: "application/vnd.google-apps.folder", Parents: []string{p}}
			f.Capabilities.CanAddChildren = true
			_ = json.NewEncoder(w).Encode(f)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/files/"+target {
			if stored.ID == "" {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(stored)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/upload/files" {
			uploads++
			typ, params, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if e != nil || typ != "multipart/related" {
				t.Errorf("invalid content type")
				w.WriteHeader(400)
				return
			}
			reader := multipart.NewReader(r.Body, params["boundary"])
			p, e := reader.NextPart()
			if e != nil {
				t.Error(e)
				w.WriteHeader(400)
				return
			}
			if e = json.NewDecoder(p).Decode(&stored); e != nil {
				t.Error(e)
				w.WriteHeader(400)
				return
			}
			p, e = reader.NextPart()
			if e != nil {
				t.Error(e)
				w.WriteHeader(400)
				return
			}
			b, e := io.ReadAll(p)
			if e != nil || !bytes.Equal(b, data) || stored.ID != target || len(stored.Parents) != 1 || stored.Parents[0] != folder {
				t.Error("wrong upload")
				w.WriteHeader(400)
				return
			}
			stored.Sha256Checksum = voiceSHA(b)
			// Simulate provider create succeeding but HTTP returning conflict.
			w.WriteHeader(409)
			return
		}
		w.WriteHeader(404)
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	d := &notesDriveClient{client: srv.Client(), api: srv.URL, uploadAPI: srv.URL + "/upload", root: root, inbox: folder}
	if err := d.ensure(context.Background(), target, cid+".ogg", "audio/ogg", data, cid); err != nil {
		t.Fatal(err)
	}
	if err := d.ensure(context.Background(), target, cid+".ogg", "audio/ogg", data, cid); err != nil {
		t.Fatal(err)
	}
	if uploads != 1 {
		t.Fatal(uploads)
	}
	validParent = false
	if err := d.ensure(context.Background(), target, cid+".ogg", "audio/ogg", data, cid); err == nil {
		t.Fatal("wrong folder accepted")
	}
}

func TestVoiceHandleFeatureGateAndNoNetworkInPoll(t *testing.T) {
	oldOwner, oldEnabled, oldInbox := owner, voiceEnabled, voiceInbox
	defer func() { owner = oldOwner; voiceEnabled = oldEnabled; voiceInbox = oldInbox }()
	owner = "77"
	d := &fakeVoiceDrive{files: map[string][]byte{}}
	dir := filepath.Join(t.TempDir(), "voice")
	s, e := newVoiceSpool(dir, d, func(context.Context, string) ([]byte, error) { t.Fatal("download in polling handler"); return nil, nil }, func(string) { t.Fatal("notification in polling handler") })
	if e != nil {
		t.Fatal(e)
	}
	voiceInbox = s
	voiceEnabled = false
	u := Update{ID: 1, Message: ownerVoice(77, 77, 11, "private")}
	if e = handle(u); e != nil {
		t.Fatal(e)
	}
	voiceEnabled = true
	if e = handle(Update{ID: 2, Message: ownerVoice(77, 88, 12, "private")}); e != nil {
		t.Fatal(e)
	}
	if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
		t.Fatal("feature off or wrong owner entered spool")
	}
	if e = handle(u); e != nil {
		t.Fatal(e)
	}
	if entries, e := os.ReadDir(dir); e != nil || len(entries) != 1 {
		t.Fatal("owner voice not durably queued")
	}
	u.Message = ownerVoice(77, 77, 13, "private")
	u.Message.Voice.FileSize = maxVoiceBytes + 1
	if e = handle(u); e != nil {
		t.Fatal(e)
	}
	if r := readVoiceReceipt(t, s, voiceID(77, 13)); r.State != "rejected" {
		t.Fatal(r.State)
	}
}

func TestVoiceMissingOAuthDefersWithoutDownloading(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "voice")
	s, e := newVoiceSpool(dir, nil, func(context.Context, string) ([]byte, error) {
		t.Fatal("download without configured Drive")
		return nil, nil
	}, func(string) { t.Fatal("false confirmation") })
	if e != nil {
		t.Fatal(e)
	}
	if e = s.accept(ownerVoice(77, 77, 21, "private"), "77"); e != nil {
		t.Fatal(e)
	}
	s.drain(context.Background(), time.Now())
	if r := readVoiceReceipt(t, s, voiceID(77, 21)); r.State != "pending" || r.Attempts != 1 || r.FileID == "" {
		t.Fatal(r.State, r.Attempts)
	}
}
