// Package clipboard holds what the admin page's Clipboard tab shares between
// browsers: one piece of text and a handful of files, kept for a day.
//
// None of it is part of the synced tree. Text pasted to move a token from one
// machine to another has no business reaching every device and every backup,
// so both live in a directory the scanner and the backup skip.
package clipboard

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/schmidt-gabriel/homesync/server/internal/crypt"
)

// DirName is relative to the data root. index.DefaultSkip names it too, so
// nothing in here is ever indexed or synced.
const DirName = ".homesync-clipboard"

const (
	MaxText = 1 << 20
	MaxFile = 2 << 30
	TTL     = 24 * time.Hour
)

var (
	ErrNotFound = errors.New("clipboard item not found")
	ErrTooLarge = errors.New("clipboard item too large")
)

const metaTextAt = "clipboard.text_at"

// Meta is the slice of the index this package needs.
type Meta interface {
	GetMeta(ctx context.Context, key, fallback string) (string, error)
	SetMeta(ctx context.Context, key, value string) error
}

type File struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	UploadedAt time.Time `json:"uploaded_at"`
}

// Text has a zero UpdatedAt when nothing has been set.
type Text struct {
	Text      string    `json:"text"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Clipboard struct {
	dir  string
	meta Meta
	key  *crypt.Key
}

func New(dataRoot string, meta Meta, key *crypt.Key) (*Clipboard, error) {
	dir := filepath.Join(dataRoot, DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create clipboard: %w", err)
	}
	return &Clipboard{dir: dir, meta: meta, key: key}, nil
}

// textFile holds the shared text. It is a file rather than a meta row so it
// goes through the same encryption as everything else: SQLite would keep a
// pasted token in plaintext, and in its free pages after it was cleared.
const textFile = "text"

func (c *Clipboard) Text(ctx context.Context) (Text, error) {
	r, _, err := crypt.Open(filepath.Join(c.dir, textFile), c.key)
	if errors.Is(err, os.ErrNotExist) {
		return Text{}, nil
	}
	if err != nil {
		return Text{}, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, MaxText+1))
	if err != nil {
		return Text{}, err
	}
	out := Text{Text: string(b)}
	at, err := c.meta.GetMeta(ctx, metaTextAt, "")
	if err != nil {
		return Text{}, err
	}
	if ms, err := strconv.ParseInt(at, 10, 64); err == nil && out.Text != "" {
		out.UpdatedAt = time.UnixMilli(ms).UTC()
	}
	return out, nil
}

func (c *Clipboard) SetText(ctx context.Context, s string, now time.Time) error {
	if len(s) > MaxText {
		return ErrTooLarge
	}
	path := filepath.Join(c.dir, textFile)
	if s == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if _, err := c.writeAtomic(path, func(w io.Writer) (int64, error) {
		if c.key != nil {
			return crypt.Encrypt(w, strings.NewReader(s), *c.key)
		}
		return io.Copy(w, strings.NewReader(s))
	}); err != nil {
		return err
	}
	return c.meta.SetMeta(ctx, metaTextAt, strconv.FormatInt(now.UnixMilli(), 10))
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (c *Clipboard) blob(id string) string    { return filepath.Join(c.dir, id) }
func (c *Clipboard) sidecar(id string) string { return filepath.Join(c.dir, id+".json") }

func (c *Clipboard) readSidecar(id string) (File, error) {
	b, err := os.ReadFile(c.sidecar(id))
	if errors.Is(err, os.ErrNotExist) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, err
	}
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return File{}, err
	}
	// The file name was checked against idPattern; the contents were not,
	// and a device with root scope can write them.
	f.ID = id
	return f, nil
}

// Files lists only what has a sidecar: the sidecar is written last, so a
// blob without one is an upload that never finished.
func (c *Clipboard) Files() ([]File, error) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, err
	}
	files := []File{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !idPattern.MatchString(id) {
			continue
		}
		f, err := c.readSidecar(id)
		if err != nil {
			continue
		}
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].UploadedAt.After(files[j].UploadedAt) })
	return files, nil
}

func (c *Clipboard) PutFile(name string, r io.Reader, now time.Time) (File, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return File{}, err
	}
	id := hex.EncodeToString(raw)

	h := sha256.New()
	size, err := c.writeAtomic(c.blob(id), func(w io.Writer) (int64, error) {
		if c.key != nil {
			return crypt.Encrypt(w, io.TeeReader(r, h), *c.key)
		}
		return io.Copy(io.MultiWriter(w, h), r)
	})
	if err != nil {
		return File{}, err
	}

	f := File{
		ID:         id,
		Name:       sanitizeName(name),
		Size:       size,
		SHA256:     hex.EncodeToString(h.Sum(nil)),
		UploadedAt: now.UTC(),
	}
	meta, _ := json.Marshal(f)
	if _, err := c.writeAtomic(c.sidecar(id), func(w io.Writer) (int64, error) {
		n, err := w.Write(meta)
		return int64(n), err
	}); err != nil {
		os.Remove(c.blob(id))
		return File{}, err
	}
	return f, nil
}

// writeAtomic writes through a temp name and renames, so an upload cut off
// halfway leaves nothing that looks like a file.
func (c *Clipboard) writeAtomic(dest string, write func(io.Writer) (int64, error)) (int64, error) {
	tmp, err := os.CreateTemp(c.dir, ".upload-*.homesync-tmp")
	if err != nil {
		return 0, err
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name()) // no-op once renamed
	}()
	n, err := write(tmp)
	if err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(tmp.Name(), dest)
}

func (c *Clipboard) Open(id string) (io.ReadSeekCloser, File, error) {
	if !idPattern.MatchString(id) {
		return nil, File{}, ErrNotFound
	}
	f, err := c.readSidecar(id)
	if err != nil {
		return nil, File{}, err
	}
	r, _, err := crypt.Open(c.blob(id), c.key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, File{}, ErrNotFound
	}
	if err != nil {
		return nil, File{}, err
	}
	return r, f, nil
}

func (c *Clipboard) Delete(id string) error {
	if !idPattern.MatchString(id) {
		return ErrNotFound
	}
	// Sidecar first: once it is gone the file is no longer listed, whatever
	// happens to the blob.
	if err := os.Remove(c.sidecar(id)); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if err := os.Remove(c.blob(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Purge removes files uploaded before `before`, and the text if it was last
// set before then. It also sweeps blobs and temp files left by uploads that
// never finished. The count covers what a user would have seen: files and
// the text.
func (c *Clipboard) Purge(ctx context.Context, before time.Time) (int, error) {
	removed := 0

	files, err := c.Files()
	if err != nil {
		return 0, err
	}
	for _, f := range files {
		if f.UploadedAt.Before(before) {
			if err := c.Delete(f.ID); err != nil && !errors.Is(err, ErrNotFound) {
				return removed, err
			}
			removed++
		}
	}

	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return removed, err
	}
	for _, e := range entries {
		name := e.Name()
		orphan := idPattern.MatchString(name)
		if orphan {
			if _, err := os.Stat(c.sidecar(name)); err == nil {
				continue
			}
		}
		if !orphan && !strings.HasSuffix(name, ".homesync-tmp") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(before) {
			os.Remove(filepath.Join(c.dir, name))
		}
	}

	text, err := c.Text(ctx)
	if err != nil {
		return removed, err
	}
	if text.Text != "" && text.UpdatedAt.Before(before) {
		if err := c.SetText(ctx, "", time.Now()); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// sanitizeName keeps only what can be offered back as a download name. The
// name is never used as a path — files are stored under their id — but it
// ends up in a Content-Disposition header and in the page.
func sanitizeName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case 0, '\r', '\n':
			return -1
		case '\\':
			return '/'
		}
		return r
	}, name)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = norm.NFC.String(strings.TrimSpace(name))
	for len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}
