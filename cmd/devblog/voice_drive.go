package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const notesDriveScope = "https://www.googleapis.com/auth/drive.file"
const notesFileFields = "id,name,mimeType,parents,trashed,sha256Checksum,appProperties,capabilities(canAddChildren)"

var driveIDPattern = regexp.MustCompile("^[A-Za-z0-9_-]{10,200}$")

type notesOAuth struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	RootID       string `json:"root_id"`
	InboxID      string `json:"inbox_id"`
	ArchiveID    string `json:"archive_id,omitempty"`
}

type notesDriveClient struct {
	client                               *http.Client
	api, uploadAPI, root, inbox, archive string
}

type notesDriveFile struct {
	ID, Name, MimeType, Sha256Checksum string
	Parents                            []string
	Trashed                            bool
	AppProperties                      map[string]string
	Capabilities                       struct {
		CanAddChildren bool
	}
}

type driveHTTPError int

func (e driveHTTPError) Error() string { return fmt.Sprintf("Drive HTTP %d", int(e)) }

func (d *notesDriveClient) request(ctx context.Context, method, endpoint, contentType string, body io.Reader, length int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("invalid Drive request")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if length >= 0 {
		req.ContentLength = length
	}
	res, err := d.client.Do(req)
	if err != nil {
		return errors.New("Drive request failed")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return driveHTTPError(res.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
	}
	return nil
}

func (d *notesDriveClient) get(ctx context.Context, id string) (notesDriveFile, error) {
	var f notesDriveFile
	if !driveIDPattern.MatchString(id) {
		return f, errors.New("invalid Drive file ID")
	}
	q := url.Values{"fields": {notesFileFields}}
	err := d.request(ctx, http.MethodGet, d.api+"/files/"+url.PathEscape(id)+"?"+q.Encode(), "", nil, -1, &f)
	return f, err
}

func (d *notesDriveClient) verifyFolder(ctx context.Context) error {
	f, err := d.get(ctx, d.inbox)
	if err != nil {
		return err
	}
	if f.ID != d.inbox || f.Name != "03_ВХОДЯЩИЕ" || f.MimeType != "application/vnd.google-apps.folder" ||
		f.Trashed || len(f.Parents) != 1 || f.Parents[0] != d.root || !f.Capabilities.CanAddChildren {
		return errors.New("inbox authorization or location changed")
	}
	return nil
}

func (d *notesDriveClient) reserve(ctx context.Context) (string, string, error) {
	if err := d.verifyFolder(ctx); err != nil {
		return "", "", err
	}
	var r struct{ IDs []string }
	err := d.request(ctx, http.MethodGet, d.api+"/files/generateIds?count=2&space=drive&type=files", "", nil, -1, &r)
	if err != nil {
		return "", "", err
	}
	if len(r.IDs) != 2 || r.IDs[0] == r.IDs[1] || !driveIDPattern.MatchString(r.IDs[0]) || !driveIDPattern.MatchString(r.IDs[1]) {
		return "", "", errors.New("invalid Drive reservation")
	}
	return r.IDs[0], r.IDs[1], nil
}

func verifyDriveFileAt(f notesDriveFile, id, name, mimeType, hash, captureID, parent string) error {
	if f.ID != id || f.Name != name || f.MimeType != mimeType || f.Trashed || len(f.Parents) != 1 ||
		f.Parents[0] != parent || f.Sha256Checksum != hash || f.AppProperties["captureId"] != captureID {
		return errors.New("Drive item verification failed")
	}
	return nil
}

func (d *notesDriveClient) verifyFile(f notesDriveFile, id, name, mimeType, hash, captureID string) error {
	return verifyDriveFileAt(f, id, name, mimeType, hash, captureID, d.inbox)
}

func (d *notesDriveClient) verifyArchive(ctx context.Context) error {
	if !driveIDPattern.MatchString(d.archive) || d.archive == d.inbox || d.archive == d.root {
		return errors.New("archive is not authorized")
	}
	f, err := d.get(ctx, d.archive)
	if err != nil {
		return err
	}
	if f.ID != d.archive || f.Name != "_архив" || f.MimeType != "application/vnd.google-apps.folder" ||
		f.Trashed || len(f.Parents) != 1 || f.Parents[0] != d.inbox {
		return errors.New("archive authorization or location changed")
	}
	return nil
}

// When replaying durable IDs, inspect BOTH reserved files before issuing any
// create. Dot may have already processed and moved the pair after the MD upload
// but before this worker persisted its done receipt. Never write into archive.
func (d *notesDriveClient) recoverArchived(ctx context.Context, r voiceReceipt, audio, md []byte) (bool, error) {
	if err := d.verifyFolder(ctx); err != nil {
		return false, err
	}
	a, aerr := d.get(ctx, r.AudioID)
	n, nerr := d.get(ctx, r.NoteID)
	var status driveHTTPError
	missing := func(err error) bool { return errors.As(err, &status) && status == http.StatusNotFound }
	if aerr != nil && !missing(aerr) {
		return false, aerr
	}
	if nerr != nil && !missing(nerr) {
		return false, nerr
	}
	outside := func(f notesDriveFile, err error) bool {
		return err == nil && (len(f.Parents) != 1 || f.Parents[0] != d.inbox)
	}
	if !outside(a, aerr) && !outside(n, nerr) {
		return false, nil
	}
	// Partial move (or unknown location) is not completion. Do not repair by
	// creating another item: the night worker may still be archiving the pair.
	if aerr != nil || nerr != nil {
		return false, errors.New("reserved pair partially archived")
	}
	if err := d.verifyArchive(ctx); err != nil {
		return false, err
	}
	if err := verifyDriveFileAt(a, r.AudioID, r.ID+".ogg", "audio/ogg", voiceSHA(audio), r.ID, d.archive); err != nil {
		return false, err
	}
	if err := verifyDriveFileAt(n, r.NoteID, r.ID+".md", "text/markdown", voiceSHA(md), r.ID, d.archive); err != nil {
		return false, err
	}
	return true, nil
}

func (d *notesDriveClient) ensure(ctx context.Context, id, name, mimeType string, data []byte, captureID string) error {
	if err := d.verifyFolder(ctx); err != nil {
		return err
	}
	hash := voiceSHA(data)
	f, err := d.get(ctx, id)
	if err == nil {
		return d.verifyFile(f, id, name, mimeType, hash, captureID)
	}
	var status driveHTTPError
	if !errors.As(err, &status) || status != http.StatusNotFound {
		return err
	}
	// The folder was explicitly authorized by Google Picker. Only the exact
	// configured parent is ever used; do not fall back to My Drive root.
	meta, err := json.Marshal(M{"id": id, "name": name, "mimeType": mimeType, "parents": []string{d.inbox},
		"appProperties": M{"captureId": captureID, "source": "telegram"}})
	if err != nil {
		return err
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Type", "application/json; charset=UTF-8")
	p, err := w.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err = p.Write(meta); err != nil {
		return err
	}
	header = make(textproto.MIMEHeader)
	header.Set("Content-Type", mimeType)
	_, err = w.CreatePart(header)
	if err != nil {
		return err
	}
	prefixLen := body.Len()
	if err = w.Close(); err != nil {
		return err
	}
	// Avoid a second in-memory copy of a potentially 16 MiB recording.
	prefix, suffix := body.Bytes()[:prefixLen], body.Bytes()[prefixLen:]
	stream := io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(data), bytes.NewReader(suffix))
	q := url.Values{"uploadType": {"multipart"}, "fields": {notesFileFields}}
	err = d.request(ctx, http.MethodPost, d.uploadAPI+"/files?"+q.Encode(), "multipart/related; boundary="+w.Boundary(), stream, int64(prefixLen+len(data)+len(suffix)), &f)
	if errors.As(err, &status) && status == http.StatusConflict {
		// A previous successful create may have lost its response. Never
		// allocate another ID; verify the reserved file and bytes.
		f, err = d.get(ctx, id)
	}
	if err != nil {
		return err
	}
	return d.verifyFile(f, id, name, mimeType, hash, captureID)
}

func configuredNotesDrive(ctx context.Context) (voiceDrive, error) {
	p := filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "notes-drive.json")
	if os.Getenv("CREDENTIALS_DIRECTORY") == "" {
		return nil, errors.New("missing Drive credentials directory")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, errors.New("Drive credentials unavailable")
	}
	defer f.Close()
	var c notesOAuth
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&c) != nil ||
		c.Scope != notesDriveScope || c.ClientID == "" || c.ClientSecret == "" || c.RefreshToken == "" ||
		!driveIDPattern.MatchString(c.RootID) || !driveIDPattern.MatchString(c.InboxID) || c.RootID == c.InboxID ||
		(c.ArchiveID != "" && (!driveIDPattern.MatchString(c.ArchiveID) || c.ArchiveID == c.RootID || c.ArchiveID == c.InboxID)) {
		return nil, errors.New("Drive OAuth configuration invalid")
	}
	cfg := oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Scopes: []string{notesDriveScope}, Endpoint: google.Endpoint}
	// Separate credentials from the existing Sheets service account. No
	// refresh token is printed, written to the spool, or used by DevBlog.
	oauthHTTP := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	oauthCtx := context.WithValue(ctx, oauth2.HTTPClient, oauthHTTP)
	client := cfg.Client(oauthCtx, &oauth2.Token{RefreshToken: c.RefreshToken})
	client.Timeout = 45 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &notesDriveClient{client: client, api: "https://www.googleapis.com/drive/v3", uploadAPI: "https://www.googleapis.com/upload/drive/v3", root: c.RootID, inbox: c.InboxID, archive: c.ArchiveID}, nil
}

func configureVoiceInbox(ctx context.Context, token string) (*voiceSpool, error) {
	d, err := configuredNotesDrive(ctx)
	// Retain the queue even if OAuth is not available. News callbacks remain
	// responsive and a restart with valid credentials resumes pending items.
	if err != nil {
		d = nil
		log.Print("voice Drive OAuth unavailable; queued notes will be retained")
	}
	return newVoiceSpool("voice-inbox", d, func(ctx context.Context, id string) ([]byte, error) { return downloadTelegramVoice(ctx, token, id) }, func(msg string) { _ = telegram("sendMessage", M{"chat_id": owner, "text": msg}, nil) })
}
