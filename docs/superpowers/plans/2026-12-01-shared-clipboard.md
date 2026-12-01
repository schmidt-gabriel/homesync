# Shared Clipboard Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A "Clipboard" tab in the admin UI where text and files put in one browser appear in every other open browser within a second.

**Architecture:** A new `internal/clipboard` package owns storage: the text in the `meta` table, files in `<data root>/.homesync-clipboard/` written through `crypt`, a 24h purge. `internal/api` exposes it under `/admin/api/clipboard*` behind `requireAdmin`, with its own SSE broadcaster that sends a revision hint on every change. `ui/index.html` gets a seventh tab.

**Tech Stack:** Go (stdlib `net/http`, `httptest`), SQLite meta table, existing `internal/crypt`, vanilla JS in the embedded page.

**Spec:** `docs/superpowers/specs/2026-12-01-shared-clipboard-design.md`

## Global Constraints

- Every route behind `requireAdmin`; no new auth.
- Text cap 1 MiB (`1 << 20`). File cap 2 GiB (`2 << 30`) per file.
- Expiry 24h for text and files.
- Files directory name `.homesync-clipboard`, in the data root, skipped by `index.DefaultSkip`.
- Encrypted with the store's key when one is set; size and sha256 always describe plaintext.
- Uploads stream to disk; never `io.ReadAll` a file body.
- Comments say why, never what (CLAUDE.md). Every new test is shown to fail once.

## Review Focus

1. **A file name with `/`, `..`, NUL or 300+ bytes in `X-File-Name`.** Stored under a generated id; the name is only metadata, so nothing escapes the directory and the download still offers a sane name. Test: `TestPutFileHostileName` (Task 1).
2. **An upload aborted halfway (browser closed).** No partial file or sidecar is left listed. Test: `TestPutFileShortReadLeavesNothing` (Task 1).
3. **Body over the cap.** 413 with nothing stored, not a truncated file. Test: `TestUploadTooLarge` (Task 2).
4. **Purge while a download is open.** Unlinking an open file is safe on Linux; the download finishes. No test, by design.
5. **Non-ASCII file names (`relatório ç.pdf`).** The download's `Content-Disposition` uses `filename*=UTF-8''…` so the browser keeps the name. Test: `TestDownloadUnicodeName` (Task 2).

---

### Task 1: `internal/clipboard` storage

**Files:**
- Create: `server/internal/clipboard/clipboard.go`
- Create: `server/internal/clipboard/clipboard_test.go`
- Modify: `server/internal/index/scan.go` (`DefaultSkip`: add `".homesync-clipboard"` beside `".trash"`)
- Modify: `server/internal/index/scan_test.go` (exclusion test)

**Interfaces:**
- Produces:
  ```go
  const DirName = ".homesync-clipboard"
  const MaxText = 1 << 20
  const MaxFile = 2 << 30
  const TTL = 24 * time.Hour
  var ErrNotFound, ErrTooLarge error

  type Meta interface { // *index.Index satisfies it
      GetMeta(ctx context.Context, key, fallback string) (string, error)
      SetMeta(ctx context.Context, key, value string) error
  }
  type File struct {
      ID string `json:"id"`; Name string `json:"name"`; Size int64 `json:"size"`
      SHA256 string `json:"sha256"`; UploadedAt time.Time `json:"uploaded_at"`
  }
  type Text struct { Text string `json:"text"`; UpdatedAt time.Time `json:"updated_at"` } // zero time when empty

  func New(dataRoot string, meta Meta, key *crypt.Key) (*Clipboard, error)
  func (c *Clipboard) Text(ctx context.Context) (Text, error)
  func (c *Clipboard) SetText(ctx context.Context, s string, now time.Time) error // len > MaxText → ErrTooLarge; "" clears
  func (c *Clipboard) Files() ([]File, error)                                    // newest first
  func (c *Clipboard) PutFile(name string, r io.Reader, now time.Time) (File, error)
  func (c *Clipboard) Open(id string) (io.ReadSeekCloser, File, error)           // plaintext reader
  func (c *Clipboard) Delete(id string) error
  func (c *Clipboard) Purge(ctx context.Context, before time.Time) (int, error)  // files + text older than `before`
  ```
- Meta keys: `clipboard.text`, `clipboard.text_at` (unix ms).

- [ ] **Step 1: Write the failing tests** in `clipboard_test.go`, each with a `t.TempDir()` root and a tiny in-memory `Meta` map:
  - `TestTextRoundTrip`: `SetText("hello")` → `Text()` is `"hello"`, `UpdatedAt == now`; `SetText("")` → `Text().Text == ""`.
  - `TestTextTooLarge`: `SetText(strings.Repeat("a", MaxText+1))` → `errors.Is(err, ErrTooLarge)`.
  - `TestPutOpenDelete`: put `"a.txt"` / `"payload"` → `File.Size == 7`, `SHA256` = hex sha256 of `"payload"`; `Files()` has 1; `Open` reads `"payload"`; `Delete` → `Files()` empty, `Open` → `ErrNotFound`.
  - `TestFilesNewestFirst`: two puts at `now` and `now+1s` → second is `[0]`.
  - `TestEncryptedAtRest`: `New(..., key)` with `crypt` test key; after put, raw bytes of `<root>/.homesync-clipboard/<id>` do not contain `"payload"`; `Open` returns `"payload"`.
  - `TestPutFileHostileName`: name `"../../etc/passwd\x00"` → no file created outside `<root>/.homesync-clipboard/` (walk `root`, assert only that dir has entries); `File.Name` contains no `/`, `\`, NUL; names over 255 bytes are truncated to ≤255 on a rune boundary; empty name becomes `"file"`.
  - `TestPutFileShortReadLeavesNothing`: reader that returns `io.ErrUnexpectedEOF` after 3 bytes → error, `Files()` empty, directory contains no leftovers.
  - `TestPurge`: text at `now-25h` and one file at `now-25h`, one at `now-1h`; `Purge(now-TTL)` returns 2 (file + text), the recent file survives, text is empty.
  - `TestOpenRejectsBadID`: `Open("../x")` and `Open("")` → `ErrNotFound`.

- [ ] **Step 2: Run, expect compile failure**
  Run: `cd server && go test ./internal/clipboard/`
  Expected: FAIL, `undefined: New`.

- [ ] **Step 3: Implement `clipboard.go`.**
  - IDs: 16 random bytes, hex. `Open`/`Delete` accept only `^[0-9a-f]{32}$`; anything else → `ErrNotFound`.
  - `PutFile`: write to `os.CreateTemp(dir, ".upload-*.homesync-tmp")`, `crypt.Encrypt` when key set else plain copy, hash plaintext via `TeeReader` (same shape as `store.Write`), rename to `<id>`, then write `<id>.json` sidecar (also temp+rename). Sidecar is written last so a crash leaves an orphan blob, never a listed file without bytes; `Files()` lists only ids that have a sidecar, and `Purge` removes blobs with no sidecar older than `before`.
  - Name sanitising: `filepath.Base` after replacing `\` with `/`, strip NUL/CR/LF, NFC (`golang.org/x/text/unicode/norm`, already a dependency), truncate to 255 bytes on a rune boundary, `"."`/`".."`/`""` → `"file"`.
  - `Open` uses `crypt.Open(path, c.key)`.
  - `MaxFile` is enforced by the caller (`http.MaxBytesReader`); `PutFile` does not re-check.

- [ ] **Step 4: Run the tests, expect PASS**
  Run: `cd server && go test -race ./internal/clipboard/`

- [ ] **Step 5: Scanner exclusion.** Add to `scan_test.go`:
  `TestScanSkipsClipboardDir`: write `<root>/.homesync-clipboard/abc` and `<root>/keep.txt`, run `ix.Scan(ctx, root, index.DefaultSkip, nil)`, assert the index has `keep.txt` and nothing under `.homesync-clipboard`. Run it before editing `DefaultSkip` (FAIL: entry indexed), add the name, run again (PASS).

- [ ] **Step 6: Commit**
  ```bash
  git add server/internal/clipboard server/internal/index/scan.go server/internal/index/scan_test.go
  git commit -m "Add clipboard storage outside the synced tree"
  ```

### Task 2: Admin API and SSE

**Files:**
- Create: `server/internal/api/clipboard.go`
- Create: `server/internal/api/clipboard_test.go`
- Modify: `server/internal/api/api.go` (`Server` gets `clipboard *clipboard.Clipboard`, `clipEvents *broadcaster`; `New` gains a `clip *clipboard.Clipboard` parameter)
- Modify: `server/internal/api/admin.go` (`adminRoutes` registers the routes below)
- Modify: `server/cmd/homesync/main.go` (build it with `clipboard.New(st.Root(), ix, key)`, pass to `api.New`, and in `runJanitor` call `clip.Purge(ctx, time.Now().Add(-clipboard.TTL))`, logging like the trash purge; if it removed anything, nothing else is needed: browsers re-fetch on their next event)

**Interfaces:**
- Consumes: Task 1's `Clipboard` methods, `MaxText`, `MaxFile`, `ErrNotFound`, `ErrTooLarge`.
- Produces (HTTP, all `requireAdmin`):
  - `GET /admin/api/clipboard` → `200 {"text":"…","text_updated_at":"RFC3339|null","files":[File…],"rev":N}`
  - `PUT /admin/api/clipboard/text` → body is the raw text (UTF-8); `204`; `>MaxText` → `413`
  - `POST /admin/api/clipboard/files` → raw body, `X-File-Name` URL-encoded (`url.PathUnescape`; on error use raw value); `201 File`; `>MaxFile` → `413`
  - `GET /admin/api/clipboard/files/{id}` → bytes, `Content-Type: application/octet-stream`, `Content-Disposition: attachment; filename="<ascii fallback>"; filename*=UTF-8''<pct-encoded>`, served with `http.ServeContent` (range support for free); unknown → `404`
  - `DELETE /admin/api/clipboard/files/{id}` → `204` / `404`
  - `GET /admin/api/clipboard/events` → SSE `event: clip\ndata: {"rev":N}\n\n` immediately on connect and after each change; heartbeat as in `events.go`
- `rev` is an in-memory `atomic.Int64` on `Server`, bumped and published to `clipEvents` after every successful mutating call. It resets on restart; the page treats any event as "re-fetch", so that is harmless.

- [ ] **Step 1: Write failing tests** in `clipboard_test.go`. Helper `newClipServer(t)` builds a real `index.Open` on a temp DB, `store.New`, `trash.New`, `ignore.NewShared(ix.DB())`, `clipboard.New`, `api.New(..., nil backups, clip)`, calls `EnableAdmin("admin","pw",false)`, and logs in via `POST /admin/api/login` to get the cookie (read `handleAdminLogin` for its body shape).
  - `TestClipboardRequiresAdmin`: each of the six routes without a cookie → `401`.
  - `TestClipboardTextRoundTrip`: PUT `"olá"` → 204; GET → `text == "olá"`, `rev >= 1`.
  - `TestClipboardFileRoundTrip`: POST with `X-File-Name: a%20b.txt` → 201, `name == "a b.txt"`; GET list has it; GET file returns body; DELETE → 204; GET file → 404.
  - `TestUploadTooLarge`: temporarily lower the cap via an unexported package var `maxUpload` (initialised to `clipboard.MaxFile`) to 10, POST 11 bytes → 413 and list empty. Same for text via `maxText`.
  - `TestDownloadUnicodeName`: upload as `relat%C3%B3rio%20%C3%A7.pdf`; `Content-Disposition` contains `filename*=UTF-8''relat%C3%B3rio%20%C3%A7.pdf`.
  - `TestClipboardEventsOnChange`: open `/admin/api/clipboard/events` with `httptest.NewServer` and a cancellable context, read the first event, PUT text, assert a second `event: clip` arrives within 2s with a larger rev.

- [ ] **Step 2: Run, expect FAIL** (`cd server && go test ./internal/api/ -run Clipboard`: undefined routes / 404s).

- [ ] **Step 3: Implement `clipboard.go` handlers.** Reuse `writeError`/`writeJSON` from the package. Generalise `broadcaster` only as far as needed: it is already rev-shaped (`chan int64`), so a second instance works unchanged; factor the SSE loop of `handleEvents` into `serveSSE(w, r, b *broadcaster, event string, current func() int64)` and have both handlers call it, so the heartbeat and drain logic exist once. Wrap bodies with `http.MaxBytesReader`; map `*http.MaxBytesError` → 413.

- [ ] **Step 4: Wire `main.go`.** Update every other `api.New` call site (`grep -rn "api.New(" server`).

- [ ] **Step 5: Run everything, expect PASS**
  Run: `cd server && go vet ./... && go test -race ./...`

- [ ] **Step 6: Commit**
  ```bash
  git add server/internal/api server/cmd/homesync/main.go
  git commit -m "Expose the clipboard on the admin API with its own event stream"
  ```

### Task 3: Clipboard tab in the UI

**Files:**
- Modify: `server/internal/api/ui/index.html` (nav button `data-tab="clipboard"` after Files; a section matching the existing tab markup; its JS beside the other tabs' code)

**Interfaces:**
- Consumes: Task 2's HTTP routes and JSON.

- [ ] **Step 1: Markup**, following the spec sketch: a "Text" card with a `<textarea>`, "Copy" and "Clear" buttons, a status line (`saving…` / `saved` / `changed elsewhere — load`) and "updated Ns ago"; a "Files" card with a drop zone, a `<input type="file" multiple>` behind "Choose…", and a table: name, size, age, Download link, × button. Reuse existing CSS classes (`table-scroll`, the existing button and card styles).

- [ ] **Step 2: Behaviour.**
  - On tab show: `GET /admin/api/clipboard`, render, open `EventSource('/admin/api/clipboard/events')`; on each `clip` event re-fetch. Close the EventSource when another tab is selected or `document.hidden`, reopen on return.
  - Textarea: `input` → debounce 500 ms → `PUT /text`. Keep `dirty` true from the first keystroke until the PUT for the latest value resolves. On re-fetch, if `document.activeElement === textarea && dirty`, do not replace; show "changed elsewhere — load" (click replaces). Otherwise replace the value, keeping the caret position.
  - Copy: `navigator.clipboard.writeText`, falling back to `textarea.select(); document.execCommand('copy')` because `navigator.clipboard` exists only in secure contexts and the server is often reached over plain http on the LAN.
  - Files: drop, picker, and `paste` events on the files card with `clipboardData.files` → one `POST /files` each, `X-File-Name: encodeURIComponent(name)`, using `XMLHttpRequest` so `upload.onprogress` can show a percentage. Pasted images without a name get `pasted-<yyyymmdd-hhmmss>.png`.
  - Download is a plain `<a href="/admin/api/clipboard/files/{id}">` (the cookie authenticates it).
  - Ages and sizes: reuse whatever formatter the page already has for the trash/backup tables.

- [ ] **Step 3: Run it.** `docker compose up -d --build`, open the admin page in two browsers (or a normal and a private window), log in to both:
  - type in A → B shows it within ~1s;
  - type in B while A is focused mid-edit → A shows "changed elsewhere", does not clobber;
  - drop a file in A → appears in B, downloads with the original name and identical sha256 (`sha256sum`);
  - paste a screenshot → uploaded as `pasted-….png`;
  - `docker compose exec -T homesync ls -la /data/.homesync-clipboard` shows the blob; with `ENCRYPTION_KEY` set, `strings` on it does not show the plaintext;
  - the Mac/CLI client never receives `.homesync-clipboard` (check `GET /v1/changes`).

- [ ] **Step 4: Commit**
  ```bash
  git add server/internal/api/ui/index.html
  git commit -m "Add the Clipboard tab to the admin page"
  ```

### Task 4: Docs and PR

- [ ] **Step 1:** Add a short paragraph to `CLAUDE.md` "Things that bite" only if something bit during the build (e.g. the http-vs-`navigator.clipboard` fallback); otherwise skip. Commit the spec and plan.
- [ ] **Step 2:** `git push -u origin shared-clipboard` and `gh pr create`; body says what it adds, why it stays out of the synced tree, and how it was verified (the Step 3 checklist of Task 3 with results).
