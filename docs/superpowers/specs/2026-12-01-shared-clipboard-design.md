# Shared clipboard in the admin UI

## Why

Moving a piece of text (a link, a token, a command) or the odd file between
my own machines. Today that means putting a file into the synced tree, which
is permanent, reaches every device and lands in backups. What is wanted is
"paste here, it shows up there", in a browser, with nothing installed.

## Goals

- A **Clipboard** tab in the admin UI. Open it in several browsers; text or
  files put there in one show up in the others within a second.
- Text and files, both.
- Ephemeral: things expire on their own.

## Non-goals

- Not reachable without the admin login. Only my own machines use it (decided).
- No history or versioning of the text.
- Not synced to devices, not in the file tree, not in backups.

## Anti-goals

- Anything pasted ending up in the synced tree or in a device's folder.
- Plaintext on the volume when encryption at rest is on.

## Approaches

- **A — clipboard tab, stored outside the tree, SSE push (chosen).**
  Instant, leaves the synced tree alone, reuses the server's SSE pattern.
- B — same, but the page polls every few seconds. Less server code, visible
  lag and constant traffic; the SSE pattern already exists, so little saved.
- C — a `_clipboard/` folder inside the synced tree. Reuses everything and
  shows in Finder, but every paste reaches every device, is subject to scopes
  and ignore rules, and lands in backups and trash.

## Design

**Storage** — new package `internal/clipboard`.
- *Text:* one shared text, last writer wins, kept in the `meta` table under
  `clipboard.text` with `clipboard.text_at` (ms). Size cap 1 MiB.
- *Files:* a hidden directory `.homesync-clipboard/` in the data root, next to
  the trash dir, so the scanner/watcher already skip it the same way (builder
  confirms how the trash dir is excluded and does the same). Each file is
  `<id>` plus a `<id>.json` sidecar with the original name, size, sha256,
  upload time. Written through the same `crypt` path as `store.Put`, so it is
  encrypted when a key is set. Upload cap 2 GiB per file (my call).
- *Expiry:* text and files older than 24h are removed (my call). The janitor
  that purges the trash calls `clipboard.Purge`. Manual delete per file and
  "clear text" too.

**API** (all behind `requireAdmin`):
- `GET    /admin/api/clipboard` → `{text, text_at, files:[{id,name,size,uploaded_at}], rev}`
- `PUT    /admin/api/clipboard/text` → sets the text (empty body clears it)
- `POST   /admin/api/clipboard/files` → raw body upload, name in `X-File-Name`
  (URL-encoded); streamed to disk, never buffered whole in memory
- `GET    /admin/api/clipboard/files/{id}` → download with
  `Content-Disposition: attachment` and the original name
- `DELETE /admin/api/clipboard/files/{id}`
- `GET    /admin/api/clipboard/events` → SSE; sends a revision counter on every
  change, plus heartbeats. Same "hint to look" rule as `/v1/events`: the page
  re-fetches `GET /admin/api/clipboard` on every event, so a dropped event
  costs nothing. A separate broadcaster from the device one.

**UI** — a seventh tab, "Clipboard":
```
┌ Text ───────────────────────────────── updated 12s ago ┐
│ [ textarea                                           ] │
│ [Copy]  [Clear]                  saved ✓ / saving…     │
├ Files ──────────────────────────────────────────────── ┤
│  drop files here or [Choose…]                          │
│  report.pdf     2.1 MB   3 min ago   [Download] [×]    │
└──────────────────────────────────────────────────────── ┘
```
- The textarea saves on a short debounce (~500 ms after typing stops). An
  incoming remote change does not overwrite the textarea while it has focus
  and unsaved edits; it shows "changed elsewhere — [load]" instead.
- Paste of an image/file from the OS clipboard (Ctrl/Cmd+V on the files area)
  uploads it.
- The SSE stream is opened only while the tab is visible.

## Testing

- Go tests for the clipboard package: text round-trip, file put/get/delete,
  encryption on (bytes on disk differ from plaintext), purge by age, name
  sanitising (`../` in `X-File-Name` cannot escape the directory).
- API tests: auth required on every route, SSE emits after a PUT.
- The scanner does not index `.homesync-clipboard/` — a test that fails if
  the exclusion is removed.
- Run it: two browsers against `docker compose up`, paste in one, see it in
  the other.

## Left to the builder

- Exact JSON field names, the debounce timing, CSS consistent with the
  existing tabs.
