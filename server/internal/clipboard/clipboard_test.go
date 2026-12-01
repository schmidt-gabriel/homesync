package clipboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/schmidt-gabriel/homesync/server/internal/crypt"
)

type memMeta struct {
	mu sync.Mutex
	m  map[string]string
}

func (m *memMeta) GetMeta(_ context.Context, key, fallback string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.m[key]; ok {
		return v, nil
	}
	return fallback, nil
}

func (m *memMeta) SetMeta(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[key] = value
	return nil
}

func newTest(t *testing.T, key *crypt.Key) (*Clipboard, string) {
	c, root, _ := newTestMeta(t, key)
	return c, root
}

func newTestMeta(t *testing.T, key *crypt.Key) (*Clipboard, string, *memMeta) {
	t.Helper()
	root := t.TempDir()
	meta := &memMeta{m: map[string]string{}}
	c, err := New(root, meta, key)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, root, meta
}

func testKey(t *testing.T) *crypt.Key {
	t.Helper()
	text, err := crypt.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypt.ParseKey(text)
	if err != nil {
		t.Fatal(err)
	}
	return &key
}

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func readAll(t *testing.T, c *Clipboard, id string) string {
	t.Helper()
	r, _, err := c.Open(id)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(b)
}

func TestTextRoundTrip(t *testing.T) {
	c, _ := newTest(t, nil)
	ctx := context.Background()

	if err := c.SetText(ctx, "hello", now); err != nil {
		t.Fatal(err)
	}
	got, err := c.Text(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "hello" || !got.UpdatedAt.Equal(now) {
		t.Fatalf("got %+v", got)
	}

	if err := c.SetText(ctx, "", now); err != nil {
		t.Fatal(err)
	}
	got, _ = c.Text(ctx)
	if got.Text != "" {
		t.Fatalf("text not cleared: %q", got.Text)
	}
}

func TestTextTooLarge(t *testing.T) {
	c, _ := newTest(t, nil)
	err := c.SetText(context.Background(), strings.Repeat("a", MaxText+1), now)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestPutOpenDelete(t *testing.T) {
	c, _ := newTest(t, nil)
	f, err := c.PutFile("a.txt", strings.NewReader("payload"), now)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("payload"))
	if f.Size != 7 || f.SHA256 != hex.EncodeToString(sum[:]) || f.Name != "a.txt" {
		t.Fatalf("got %+v", f)
	}

	files, err := c.Files()
	if err != nil || len(files) != 1 || files[0].ID != f.ID {
		t.Fatalf("Files = %+v, %v", files, err)
	}
	if got := readAll(t, c, f.ID); got != "payload" {
		t.Fatalf("content = %q", got)
	}

	if err := c.Delete(f.ID); err != nil {
		t.Fatal(err)
	}
	files, _ = c.Files()
	if len(files) != 0 {
		t.Fatalf("still listed: %+v", files)
	}
	if _, _, err := c.Open(f.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open after delete: %v", err)
	}
}

func TestFilesNewestFirst(t *testing.T) {
	c, _ := newTest(t, nil)
	c.PutFile("old", strings.NewReader("1"), now)
	newer, _ := c.PutFile("new", strings.NewReader("2"), now.Add(time.Second))
	files, _ := c.Files()
	if len(files) != 2 || files[0].ID != newer.ID {
		t.Fatalf("order: %+v", files)
	}
}

func TestEncryptedAtRest(t *testing.T) {
	text, err := crypt.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypt.ParseKey(text)
	if err != nil {
		t.Fatal(err)
	}
	c, root := newTest(t, &key)
	f, err := c.PutFile("secret.txt", strings.NewReader("payload"), now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, DirName, f.ID))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("payload")) {
		t.Fatal("plaintext on disk")
	}
	if f.Size != 7 {
		t.Fatalf("size describes ciphertext: %d", f.Size)
	}
	if got := readAll(t, c, f.ID); got != "payload" {
		t.Fatalf("content = %q", got)
	}
}

func TestPutFileHostileName(t *testing.T) {
	c, root := newTest(t, nil)
	f, err := c.PutFile("../../etc/passwd\x00", strings.NewReader("x"), now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(f.Name, "/\\\x00") {
		t.Fatalf("name kept separators: %q", f.Name)
	}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error {
		rel, _ := filepath.Rel(root, p)
		if rel != "." && rel != DirName && !strings.HasPrefix(rel, DirName+string(filepath.Separator)) {
			t.Errorf("wrote outside the clipboard directory: %s", rel)
		}
		return nil
	})

	long, _ := c.PutFile(strings.Repeat("é", 200), strings.NewReader("x"), now)
	if len(long.Name) > 255 || !utf8.ValidString(long.Name) {
		t.Fatalf("long name: %d bytes, valid=%v", len(long.Name), utf8.ValidString(long.Name))
	}

	for _, name := range []string{"", ".", ".."} {
		f, _ := c.PutFile(name, strings.NewReader("x"), now)
		if f.Name != "file" {
			t.Errorf("name %q became %q, want file", name, f.Name)
		}
	}
}

type failingReader struct{ sent bool }

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "abc"), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func TestPutFileShortReadLeavesNothing(t *testing.T) {
	c, root := newTest(t, nil)
	if _, err := c.PutFile("a", &failingReader{}, now); err == nil {
		t.Fatal("expected an error")
	}
	files, _ := c.Files()
	if len(files) != 0 {
		t.Fatalf("listed: %+v", files)
	}
	entries, _ := os.ReadDir(filepath.Join(root, DirName))
	if len(entries) != 0 {
		t.Fatalf("leftovers: %v", entries)
	}
}

func TestPurge(t *testing.T) {
	c, _ := newTest(t, nil)
	ctx := context.Background()
	c.SetText(ctx, "old", now.Add(-25*time.Hour))
	c.PutFile("old", strings.NewReader("1"), now.Add(-25*time.Hour))
	recent, _ := c.PutFile("recent", strings.NewReader("2"), now.Add(-time.Hour))

	n, err := c.Purge(ctx, now.Add(-TTL))
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("purged %d, want 2", n)
	}
	files, _ := c.Files()
	if len(files) != 1 || files[0].ID != recent.ID {
		t.Fatalf("survivors: %+v", files)
	}
	if txt, _ := c.Text(ctx); txt.Text != "" {
		t.Fatalf("text survived: %q", txt.Text)
	}
}

func TestPurgeKeepsRecentText(t *testing.T) {
	c, _ := newTest(t, nil)
	ctx := context.Background()
	c.SetText(ctx, "fresh", now.Add(-time.Hour))
	if n, _ := c.Purge(ctx, now.Add(-TTL)); n != 0 {
		t.Fatalf("purged %d", n)
	}
	if txt, _ := c.Text(ctx); txt.Text != "fresh" {
		t.Fatalf("text = %q", txt.Text)
	}
}

func TestOpenRejectsBadID(t *testing.T) {
	c, _ := newTest(t, nil)
	for _, id := range []string{"", "../x", strings.Repeat("g", 32)} {
		if _, _, err := c.Open(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Open(%q) = %v", id, err)
		}
		if err := c.Delete(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Delete(%q) = %v", id, err)
		}
	}
}

// The text is what people paste to move a token between machines, so with a
// key set it must be no more readable on a stolen disk than a synced file is.
func TestTextEncryptedAtRest(t *testing.T) {
	c, root, meta := newTestMeta(t, testKey(t))
	ctx := context.Background()
	if err := c.SetText(ctx, "segredo-123", now); err != nil {
		t.Fatal(err)
	}
	for k, v := range meta.m {
		if strings.Contains(v, "segredo-123") {
			t.Errorf("meta %s holds the plaintext", k)
		}
	}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("segredo-123")) {
				t.Errorf("%s holds the plaintext", p)
			}
		}
		return nil
	})
	if got, _ := c.Text(ctx); got.Text != "segredo-123" {
		t.Fatalf("Text = %q", got.Text)
	}
}

// A root-scoped device can write into the data root, this directory included,
// and the page puts the id into a URL. An id taken from the sidecar's contents
// could point the Delete button at another admin route.
func TestSidecarIDComesFromItsFileName(t *testing.T) {
	c, root := newTest(t, nil)
	f, err := c.PutFile("a", strings.NewReader("x"), now)
	if err != nil {
		t.Fatal(err)
	}
	planted := `{"id":"../../backup/history","name":"a","size":1,"uploaded_at":"2026-12-01T12:00:00Z"}`
	if err := os.WriteFile(filepath.Join(root, DirName, f.ID+".json"), []byte(planted), 0o644); err != nil {
		t.Fatal(err)
	}
	files, _ := c.Files()
	if len(files) != 1 || files[0].ID != f.ID {
		t.Fatalf("Files = %+v, want id %s", files, f.ID)
	}
	if _, got, err := c.Open(f.ID); err != nil || got.ID != f.ID {
		t.Fatalf("Open = %+v, %v", got, err)
	}
}
