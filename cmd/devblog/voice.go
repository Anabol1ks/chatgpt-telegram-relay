package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const maxVoiceBytes = 16 << 20       // same ceiling as Grisha OS notes
const maxSpoolAudioBytes = 128 << 20 // avoid filling the existing VPS during outages
const maxReceipts = 256
const maxReceiptBytes = 4096
const maxReceiptQueueBytes = maxReceipts * maxReceiptBytes
const receiptRetention = 7 * 24 * time.Hour // Telegram retains unconsumed updates <=24h; keep longer
var (
	voiceEnabled     bool
	voiceInbox       *voiceSpool
	voiceUnavailable = make(chan string, 1)
	errInvalidVoice  = errors.New("invalid or oversized voice recording")
	voiceIDPattern   = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
	voicePathPattern = regexp.MustCompile("^[A-Za-z0-9_./-]+$")
)

type VoiceMessage struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
}

func isOwnerPrivate(m Message, allowed string) bool {
	return allowed != "" && m.ID > 0 && m.From.ID > 0 && !m.From.IsBot &&
		m.Chat.Type == "private" && fmt.Sprint(m.From.ID) == allowed &&
		fmt.Sprint(m.Chat.ID) == allowed
}

// A repeated Telegram update for the same message always identifies the same
// capture, even across restarts. A forwarded/re-recorded voice in a new message
// is a different capture. Namespace is specific to this bot installation.
func voiceID(chat, message int64) string {
	x := sha256.Sum256([]byte(fmt.Sprintf("grisha-os-devblog-voice-v1:%d:%d", chat, message)))
	x[6] = (x[6] & 15) | 0x40
	x[8] = (x[8] & 63) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", x[:4], x[4:6], x[6:8], x[8:10], x[10:16])
}

type voiceReceipt struct {
	ID, Created, FileID        string
	AudioID, NoteID, AudioHash string
	Attempts                   int
	Next                       time.Time
	State                      string // pending, done, rejected
	Notified                   bool
}

type voiceDrive interface {
	reserve(context.Context) (string, string, error)
	ensure(context.Context, string, string, string, []byte, string) error
	recoverArchived(context.Context, voiceReceipt, []byte, []byte) (bool, error)
}

type voiceSpool struct {
	dir      string
	drives   voiceDrive
	download func(context.Context, string) ([]byte, error)
	notify   func(string)
}

func newVoiceSpool(dir string, d voiceDrive, download func(context.Context, string) ([]byte, error), notify func(string)) (*voiceSpool, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe voice spool directory")
	}
	return &voiceSpool{dir: dir, drives: d, download: download, notify: notify}, nil
}

func (s *voiceSpool) receiptPath(id string) string { return filepath.Join(s.dir, id+".json") }
func (s *voiceSpool) audioPath(id string) string   { return filepath.Join(s.dir, id+".ogg") }

// Sync the content and its atomic rename before the Telegram offset advances.
// Never acknowledge a memory-only queue entry.
func atomicSpoolWrite(dst string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(dst), ".write-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *voiceSpool) save(r voiceReceipt) error {
	if !voiceIDPattern.MatchString(r.ID) {
		return errors.New("invalid receipt")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(b) > maxReceiptBytes {
		return errors.New("voice receipt exceeds size limit")
	}
	return atomicSpoolWrite(s.receiptPath(r.ID), b)
}

func (s *voiceSpool) capacity() (bool, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return false, err
	}
	var count int
	var used int64
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !strings.HasSuffix(entry.Name(), ".json") || !voiceIDPattern.MatchString(id) {
			continue
		}
		info, e := entry.Info()
		if e != nil {
			return false, e
		}
		if !info.Mode().IsRegular() || info.Size() > maxReceiptBytes {
			return false, errors.New("invalid spool receipt")
		}
		count++
		used += info.Size()
	}
	// Reserve the full bounded record size; existing receipts may grow while
	// the uploader stores generated Drive IDs and retry metadata.
	return count < maxReceipts && used <= maxReceiptQueueBytes-maxReceiptBytes, nil
}

func (s *voiceSpool) capacityNotice() error {
	// One fixed-size, durable coalesced notice is reserved outside the receipt
	// budget. Advance Telegram offset only after this marker is durable.
	return atomicSpoolWrite(filepath.Join(s.dir, "capacity.notice"), []byte("queue full"))
}

func (s *voiceSpool) notifyCapacity() {
	queued := filepath.Join(s.dir, "capacity.notice")
	sending := filepath.Join(s.dir, "capacity-sending.notice")
	if _, err := os.Stat(sending); err != nil {
		if !os.IsNotExist(err) {
			log.Print("voice capacity notice unavailable")
			return
		}
		if err = os.Rename(queued, sending); err != nil {
			if !os.IsNotExist(err) {
				log.Print("voice capacity notice unavailable")
			}
			return
		}
	}
	s.notify("Очередь голосовых заметок заполнена. Одна или несколько записей не приняты; повторите позже.")
	if err := os.Remove(sending); err != nil && !os.IsNotExist(err) {
		log.Print("voice capacity notice cleanup failed")
	}
}

func (s *voiceSpool) accept(m Message, allowed string) error {
	if !isOwnerPrivate(m, allowed) || m.Voice == nil {
		return nil
	}
	id := voiceID(m.Chat.ID, m.ID)
	if _, err := os.Stat(s.receiptPath(id)); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return errors.New("voice receipt unavailable")
	}
	space, err := s.capacity()
	if err != nil {
		return errors.New("voice receipt capacity unavailable")
	}
	if !space {
		return s.capacityNotice()
	}
	r := voiceReceipt{ID: id, FileID: m.Voice.FileID, Created: time.Unix(m.Date, 0).UTC().Format(time.RFC3339), State: "pending"}
	if m.Date <= 0 || r.FileID == "" || len(r.FileID) > 1024 || m.Voice.FileSize < 0 || m.Voice.FileSize > maxVoiceBytes {
		r.State = "rejected"
		r.FileID = ""
		return s.save(r)
	}
	return s.save(r)
}

func validVoice(b []byte) bool {
	return len(b) >= 32 && len(b) <= maxVoiceBytes && bytes.HasPrefix(b, []byte("OggS")) &&
		bytes.Contains(b[:min(4096, len(b))], []byte("OpusHead"))
}
func voiceSHA(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func readVoiceFile(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxVoiceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxVoiceBytes {
		return nil, errInvalidVoice
	}
	return b, nil
}

func (s *voiceSpool) audio(ctx context.Context, r *voiceReceipt) ([]byte, error) {
	p := s.audioPath(r.ID)
	b, err := readVoiceFile(p)
	if os.IsNotExist(err) {
		entries, e := os.ReadDir(s.dir)
		if e != nil {
			return nil, e
		}
		var used int64
		for _, entry := range entries {
			id := strings.TrimSuffix(entry.Name(), ".ogg")
			if !strings.HasSuffix(entry.Name(), ".ogg") || !voiceIDPattern.MatchString(id) {
				continue
			}
			info, e := entry.Info()
			if e != nil {
				return nil, e
			}
			used += info.Size()
		}
		if used > maxSpoolAudioBytes-maxVoiceBytes {
			return nil, errors.New("voice spool byte budget reached")
		}
		b, err = s.download(ctx, r.FileID)
		if err != nil {
			return nil, err
		}
		if !validVoice(b) {
			return nil, errInvalidVoice
		}
		if r.AudioHash != "" && voiceSHA(b) != r.AudioHash {
			return nil, errors.New("voice checksum changed")
		}
		if err = atomicSpoolWrite(p, b); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if !validVoice(b) {
		return nil, errInvalidVoice
	}
	h := voiceSHA(b)
	if r.AudioHash != "" && r.AudioHash != h {
		return nil, errors.New("voice checksum changed")
	}
	r.AudioHash = h
	return b, nil
}

func voiceMarkdown(r voiceReceipt) []byte {
	return []byte(fmt.Sprintf("---\nid: %s\ncreated: %s\nsource: telegram\ntag: \"\"\nstatus: awaiting_transcription\n---\n\n[Оригинал записи](./%s.ogg)\n\n", r.ID, r.Created, r.ID))
}

func (s *voiceSpool) upload(ctx context.Context, r *voiceReceipt) error {
	if s.drives == nil {
		return errors.New("voice Drive OAuth not configured")
	}
	b, err := s.audio(ctx, r)
	if err != nil {
		return err
	}
	// The receipt stores the generated Drive IDs and content checksum BEFORE
	// requesting either create. Replaying a lost response never allocates new files.
	replay := r.AudioID != "" && r.NoteID != ""
	if r.AudioID == "" && r.NoteID == "" {
		audioID, noteID, e := s.drives.reserve(ctx)
		if e != nil {
			return e
		}
		r.AudioID, r.NoteID = audioID, noteID
	}
	if r.AudioID == "" || r.NoteID == "" {
		return errors.New("incomplete Drive reservation")
	}
	if err = s.save(*r); err != nil {
		return err
	}
	md := voiceMarkdown(*r)
	if replay {
		done, e := s.drives.recoverArchived(ctx, *r, b, md)
		if e != nil {
			return e
		}
		if done {
			return nil
		}
	}
	if err = s.drives.ensure(ctx, r.AudioID, r.ID+".ogg", "audio/ogg", b, r.ID); err != nil {
		return err
	}
	if err = s.drives.ensure(ctx, r.NoteID, r.ID+".md", "text/markdown", md, r.ID); err != nil {
		return err
	}
	return nil
}

func (s *voiceSpool) terminal(r voiceReceipt) {
	_ = os.Remove(s.audioPath(r.ID))
	if r.Notified {
		return
	}
	// Mark before notification: a crash may omit the best-effort message, but
	// will never duplicate the note or repeatedly send the acknowledgement.
	r.Notified = true
	if s.save(r) != nil {
		log.Print("voice notification persistence failed")
		return
	}
	if r.State == "done" {
		s.notify("Голосовая заметка сохранена. Она попадёт в ночную обработку.")
	} else {
		s.notify("Запись не принята: требуется корректное голосовое сообщение до 16 МБ.")
	}
}

func (s *voiceSpool) drain(ctx context.Context, now time.Time) {
	s.notifyCapacity()
	files, err := os.ReadDir(s.dir)
	if err != nil {
		log.Print("voice spool list failed")
		return
	}
	attempted := 0
	for _, f := range files {
		if ctx.Err() != nil || attempted >= 8 {
			return
		}
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(f.Name(), ".json")
		if !voiceIDPattern.MatchString(id) {
			continue
		}
		finfo, e := f.Info()
		if e != nil || !finfo.Mode().IsRegular() || finfo.Size() > maxReceiptBytes {
			log.Print("voice receipt invalid")
			continue
		}
		data, err := os.ReadFile(s.receiptPath(id))
		var r voiceReceipt
		if err != nil || json.Unmarshal(data, &r) != nil || r.ID != id {
			log.Print("voice receipt unreadable")
			continue
		}
		if r.State == "done" || r.State == "rejected" {
			s.terminal(r) // recovery after crash between receipt and cleanup
			if r.Notified && now.Sub(finfo.ModTime()) > receiptRetention {
				if _, e := os.Stat(s.audioPath(id)); os.IsNotExist(e) {
					if e = os.Remove(s.receiptPath(id)); e != nil {
						log.Print("voice expired receipt cleanup failed")
					}
				}
			}
			continue
		}
		if r.State != "pending" || now.Before(r.Next) {
			continue
		}
		attempted++
		err = s.upload(ctx, &r)
		switch {
		case err == nil:
			r.State = "done"
		case errors.Is(err, errInvalidVoice):
			r.State = "rejected"
		default:
			r.Attempts++
			r.Next = now.Add(time.Duration(1<<min(r.Attempts, 6)) * time.Minute)
			if s.save(r) != nil {
				log.Print("voice receipt retry persistence failed")
			}
			log.Print("voice upload deferred")
			continue
		}
		r.FileID = ""
		if s.save(r) != nil {
			log.Print("voice completion persistence failed")
			continue
		}
		s.terminal(r)
	}
}

func (s *voiceSpool) run(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		s.drain(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func downloadTelegramVoice(ctx context.Context, token, fileID string) ([]byte, error) {
	var f struct {
		Path string `json:"file_path"`
		Size int64  `json:"file_size"`
	}
	if err := telegram("getFile", M{"file_id": fileID}, &f); err != nil {
		return nil, errors.New("voice getFile failed")
	}
	if f.Size < 0 || f.Size > maxVoiceBytes {
		return nil, errInvalidVoice
	}
	if !voicePathPattern.MatchString(f.Path) || strings.HasPrefix(f.Path, "/") ||
		path.Clean(f.Path) != f.Path || strings.Contains(f.Path, "..") || f.Path == "." {
		return nil, errors.New("invalid Telegram file path")
	}
	// Never log the URL (it contains the bot token), or follow redirects.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/file/bot"+token+"/"+f.Path, nil)
	if err != nil {
		return nil, errors.New("voice request invalid")
	}
	transport := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := transport.Do(req)
	if err != nil {
		return nil, errors.New("voice download unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("voice download failed")
	}
	if res.ContentLength > maxVoiceBytes {
		return nil, errInvalidVoice
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxVoiceBytes+1))
	if err != nil {
		return nil, errors.New("voice download interrupted")
	}
	if !validVoice(b) {
		return nil, errInvalidVoice
	}
	return b, nil
}
