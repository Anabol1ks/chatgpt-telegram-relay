package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

func validPickedFolders(ids, inbox, archive string) bool {
	p := strings.Split(ids, ",")
	return len(p) == 2 && ((p[0] == inbox && p[1] == archive) || (p[0] == archive && p[1] == inbox))
}

// This optional, interactive, LOCAL bootstrap never contacts Telegram or
// Sheets. Run on the owner's trusted workstation, not on the deployed VPS.
func authorizeVoiceDrive(args []string) error {
	if len(args) != 5 || !driveIDPattern.MatchString(args[1]) || !driveIDPattern.MatchString(args[2]) || !driveIDPattern.MatchString(args[3]) ||
		args[1] == args[2] || args[1] == args[3] || args[2] == args[3] {
		return errors.New("usage: devblog --authorize-voice-drive DESKTOP_CLIENT_JSON ROOT_ID INBOX_ID ARCHIVE_ID OUTPUT_JSON")
	}
	if _, err := os.Stat(args[4]); !os.IsNotExist(err) {
		return errors.New("output already exists or is inaccessible; choose a fresh private path")
	}
	f, err := os.Open(args[0])
	if err != nil {
		return errors.New("cannot read Desktop OAuth client JSON")
	}
	defer f.Close()
	var source struct {
		Installed struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		}
	}
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&source) != nil ||
		source.Installed.ClientID == "" || source.Installed.ClientSecret == "" {
		return errors.New("a dedicated Google Desktop OAuth client is required")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("local OAuth callback unavailable")
	}
	defer listener.Close()
	var stateBytes [32]byte
	if _, err = rand.Read(stateBytes[:]); err != nil {
		return errors.New("OAuth state generation failed")
	}
	state := hex.EncodeToString(stateBytes[:])
	verifier := oauth2.GenerateVerifier()
	cfg := oauth2.Config{
		ClientID: source.Installed.ClientID, ClientSecret: source.Installed.ClientSecret,
		Endpoint: google.Endpoint, Scopes: []string{notesDriveScope},
		RedirectURL: "http://" + listener.Addr().String() + "/callback",
	}
	cfg.Endpoint.AuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	type authResult struct {
		code  string
		valid bool
	}
	result := make(chan authResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet || r.URL.Query().Get("state") != state {
			http.Error(w, "Invalid callback", http.StatusBadRequest)
			return
		}
		q := r.URL.Query()
		res := authResult{code: q.Get("code"), valid: q.Get("error") == "" && q.Get("code") != "" &&
			validPickedFolders(q.Get("picked_file_ids"), args[2], args[3]) && q.Get("scope") == notesDriveScope}
		select {
		case result <- res:
		default:
		}
		fmt.Fprintln(w, "Callback received. Close this tab and check the local terminal. No token is shown here.")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(listener)
	defer srv.Close()
	authURL := cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("prompt", "consent"), oauth2.SetAuthURLParam("trigger_onepick", "true"),
		oauth2.SetAuthURLParam("allow_folder_selection", "true"), oauth2.SetAuthURLParam("allow_multiple", "true"), oauth2.SetAuthURLParam("file_ids", args[2]+","+args[3]),
		oauth2.SetAuthURLParam("mimetypes", "application/vnd.google-apps.folder"),
		oauth2.SetAuthURLParam("include_granted_scopes", "false"))
	fmt.Println("Open this local authorization URL in your trusted browser; choose only 03_ВХОДЯЩИЕ and its _архив folder:")
	fmt.Println(authURL)
	var res authResult
	select {
	case res = <-result:
	case <-ctx.Done():
		return errors.New("OAuth authorization timed out")
	}
	if !res.valid {
		return errors.New("OAuth authorization declined, wrong folder, or unexpected scope")
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: 45 * time.Second})
	token, err := cfg.Exchange(ctx, res.code, oauth2.VerifierOption(verifier))
	if err != nil || token.RefreshToken == "" {
		return errors.New("OAuth code exchange failed or no offline refresh token was issued")
	}
	if scope, ok := token.Extra("scope").(string); ok && strings.TrimSpace(scope) != notesDriveScope {
		return errors.New("unexpected OAuth token scope")
	}
	d := &notesDriveClient{client: cfg.Client(ctx, token), api: "https://www.googleapis.com/drive/v3",
		uploadAPI: "https://www.googleapis.com/upload/drive/v3", root: args[1], inbox: args[2], archive: args[3]}
	if err = d.verifyFolder(ctx); err != nil {
		return errors.New("Drive folder verification failed; no credential written")
	}
	if err = d.verifyArchive(ctx); err != nil {
		return errors.New("Drive archive verification failed; no credential written")
	}
	output, err := os.OpenFile(args[4], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("cannot create private credential file")
	}
	cfgFile := notesOAuth{ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, RefreshToken: token.RefreshToken,
		Scope: notesDriveScope, RootID: args[1], InboxID: args[2], ArchiveID: args[3]}
	if err = json.NewEncoder(output).Encode(cfgFile); err != nil {
		_ = output.Close()
		_ = os.Remove(args[4])
		return errors.New("credential write failed")
	}
	if err = output.Sync(); err != nil {
		_ = output.Close()
		_ = os.Remove(args[4])
		return errors.New("credential sync failed")
	}
	if err = output.Close(); err != nil {
		_ = os.Remove(args[4])
		return errors.New("credential close failed")
	}
	fmt.Println("Verified the exact inbox and archive. Credential saved to the requested private file; do not print or commit it.")
	return nil
}
