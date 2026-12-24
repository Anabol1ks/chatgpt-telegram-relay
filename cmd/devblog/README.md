# DevBlog

Run one worker per Telegram bot (no other poller or webhook). The legacy Vercel handler remains independent. Build and test inside this nested module with go test ./..., go vet ./... and CGO_ENABLED=0 GOOS=linux go build -o devblog . on Linux. Install the executable in /usr/local/bin and the unit in /etc/systemd/system.

Use a mode 0700 /opt/devblog directory. Create telegram.env with TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID, sheet.env with SHEET_ID, and google.json with the service account credential. Keep secret files mode 0600. Share only the target workbook with the service account. Enable devblog.service after systemctl daemon-reload. Rotate Telegram credentials together with all other senders.

Findings (first tab, sheet id 0) is append-only. A:I are unique ASCII id, date, category, title, description, HTTPS link, score, optional experiment, ready. J:Q store Telegram message id, like/dislike, saved, experiment, seen, published, update id and previous flags. Reactions (sheet id 1) stores update id, date, finding id, action, result and message id. Keep row order stable and use filter views. The worker writes pending before sending. Inspect pending/uncertain rows manually before any retry to avoid duplicate messages. A single worker owns status and reactions. Telegram commands: /devblog /history /saved /experiments /published /stats /preferences. Lists show the last ten matches.


## Optional Grisha OS voice inbox (disabled by default)

This is part of the existing single DevBlog consumer, not a second poller or
webhook. Existing callback/menu/notification code is unchanged. With
`NOTES_TELEGRAM_ENABLED=1`, only Telegram voice messages from the configured
owner in their private chat are accepted. Ordinary text remains a menu command.
The worker uses a durable local receipt/spool, bounded Ogg/Opus files (16 MiB),
and an independent uploader (up to eight attempts per scan, 128 MiB raw-spool budget, 256 receipts at up to 4 KiB each / 1 MiB total). It reserves both Drive IDs before creating files;
the Ogg is written first, then the Markdown. On replay, if both reserved items
were already archived by the night worker, it verifies the exact IDs, original
names, checksums, capture IDs and authorized archive parent, and recovers
completion without writing into the archive. Partial or unknown moves defer.
It does not acknowledge "saved"
until both files have been verified by ID, parent and SHA256. A failure retains
the receipt for retry, not a duplicate note. Telegram notifications on
successful uploads are best-effort; the files are the source of truth.

### One-time, local, owner-authorized Google setup

The existing Sheets service account cannot upload new files into personal My
Drive. Do not copy Grisha OS's Windows-protected token, grant the GSync broad
scope, or put OAuth secrets in the repository. Use a dedicated **Desktop** OAuth
client in the owner's Google Cloud project, with Drive API and Picker API enabled.
The owner grants only [drive.file and the inbox/archive folders via Google Picker](https://developers.google.com/workspace/drive/picker/guides/desktop-mobile-picker);
this is not an all-files grant. Desktop Picker requires the drive.file scope
alone. Google OAuth apps in Testing can have short-lived refresh tokens; decide
the appropriate publishing mode before relying on long-term unattended operation.

On the owner's trusted workstation, in this nested module (one-time, no VPS or
Telegram connection required), run:

```bash
go run . --authorize-voice-drive /private/client.json ROOT_ID INBOX_ID ARCHIVE_ID /private/notes-drive.json
```

Use the known vault root, exact `03_ВХОДЯЩИЕ` folder, and its exact `_архив` folder IDs.
Open the printed authorization URL, select only those two folders, and confirm
the account. The local setup uses a 127.0.0.1 callback, state and PKCE, and
verifies the folders' IDs, names, immediate parent relationships, and inbox write
permission before writing the credential. The worker never writes to the archive.
No token is printed. The output must be a new file in an existing private local
directory; never share the file in chat, paste its contents, or commit it.
On Windows, Go's 0600 mode alone is not an NTFS ACL guarantee. Create a private
directory under your own user profile (not Downloads, a shared directory, or
synced storage), verify that only your Windows account and the required trusted
system administrators can read it using `icacls <private-directory>`, remove
unwanted inherited grants before the command, and verify the resulting file ACL.
The generated file contains sensitive client and refresh token information.

### Planned host activation (not performed by this change)

Transfer the verified generated credential by an authorized secure channel
to `/opt/devblog/notes-drive.json`, owned by root, mode 0600. Create a systemd
drop-in for the existing devblog.service, without altering the Sheets or
Telegram credentials:

```ini
[Service]
LoadCredential=notes-drive.json:/opt/devblog/notes-drive.json
Environment=NOTES_TELEGRAM_ENABLED=1
```

Build and verify the same worker binary; keep the prior binary for rollback.
Run daemon-reload and restart the **single existing** service only after the
owner authorizes the Drive access and the exact activation. Verify service
health and existing news callback before an owner-sent synthetic voice. Check
the actual Ogg + Markdown in the configured inbox, then test the next night
run. Never send or read personal audio just to validate deployment.

The spool is under the systemd StateDirectory (`/var/lib/devblog/voice-inbox`).
Files are private 0600, directory 0700. Once the upload is verified the local
raw copy is removed; compact receipts retain IDs/state/checksum for deduplication.
Terminal receipts with notification attempted and raw copy removed may be
pruned after seven days (longer than Telegram's 24-hour update retention).
Pending receipts are never pruned. On controlled capacity exhaustion, the
worker refuses the new voice, durably records a coalesced rejection notice,
advances the update offset and lets existing DevBlog callbacks continue.
The notice is delivered by the independent drain and never promises the
recording is saved. Actual disk-write/fsync errors are different: no receipt or
offset acknowledgement can be safely claimed, so the poll loop retries
(fail closed), reports the failure and asynchronously alerts the owner. Offset
persistence also uses a synced temporary file, atomic rename and directory
fsync; if any operation fails after receipt persistence, the replayed update
deduplicates. No guarantee is claimed when the storage itself loses durable state. If Google access is unavailable,
pending recordings remain queued and retry with capped backoff. Without configured OAuth only Telegram file IDs are queued; no recordings are downloaded until credentials are configured. The feature must not be enabled before this setup is verified. Invalid or
oversized voice messages are rejected explicitly. A disk-write failure cannot
be acknowledged as queued. The feature flag is off by default, so old
installations need no new credential. To disable, remove the drop-in flag and
restart the same service; outstanding spool is retained. The existing email
relay endpoint and DevBlog callbacks remain independent of voice upload.

