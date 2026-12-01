package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/schmidt-gabriel/homesync/server/internal/clipboard"
	"github.com/schmidt-gabriel/homesync/server/internal/ignore"
	"github.com/schmidt-gabriel/homesync/server/internal/index"
	"github.com/schmidt-gabriel/homesync/server/internal/store"
	"github.com/schmidt-gabriel/homesync/server/internal/trash"
)

type clipEnv struct {
	srv    *httptest.Server
	cookie *http.Cookie
}

func newClipServer(t *testing.T) *clipEnv {
	t.Helper()
	ix, err := index.Open(filepath.Join(t.TempDir(), "homesync.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	st, err := store.New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := trash.New(st.Root())
	if err != nil {
		t.Fatal(err)
	}
	clip, err := clipboard.New(st.Root(), ix, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := New(ix, st, tr, ignore.NewShared(ix.DB()), nil, clip)
	s.EnableAdmin("admin", "pw", false)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/admin/api/login", "application/json",
		strings.NewReader(`{"username":"admin","password":"pw"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			return &clipEnv{srv: srv, cookie: c}
		}
	}
	t.Fatalf("login gave no cookie (status %d)", resp.StatusCode)
	return nil
}

func (e *clipEnv) do(t *testing.T, method, path string, body io.Reader, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, body)
	req.AddCookie(e.cookie)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type clipState struct {
	Text  string           `json:"text"`
	Files []clipboard.File `json:"files"`
	Rev   int64            `json:"rev"`
}

func (e *clipEnv) state(t *testing.T) clipState {
	t.Helper()
	resp := e.do(t, "GET", "/admin/api/clipboard", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET clipboard: %d", resp.StatusCode)
	}
	var s clipState
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClipboardRequiresAdmin(t *testing.T) {
	e := newClipServer(t)
	routes := [][2]string{
		{"GET", "/admin/api/clipboard"},
		{"PUT", "/admin/api/clipboard/text"},
		{"POST", "/admin/api/clipboard/files"},
		{"GET", "/admin/api/clipboard/files/0123456789abcdef0123456789abcdef"},
		{"DELETE", "/admin/api/clipboard/files/0123456789abcdef0123456789abcdef"},
		{"GET", "/admin/api/clipboard/events"},
	}
	for _, r := range routes {
		req, _ := http.NewRequest(r[0], e.srv.URL+r[1], strings.NewReader("x"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without a session: %d, want 401", r[0], r[1], resp.StatusCode)
		}
	}
}

func TestClipboardTextRoundTrip(t *testing.T) {
	e := newClipServer(t)
	if resp := e.do(t, "PUT", "/admin/api/clipboard/text", strings.NewReader("olá"), nil); resp.StatusCode != 204 {
		t.Fatalf("PUT text: %d", resp.StatusCode)
	}
	s := e.state(t)
	if s.Text != "olá" || s.Rev < 1 {
		t.Fatalf("state = %+v", s)
	}
}

func TestClipboardFileRoundTrip(t *testing.T) {
	e := newClipServer(t)
	resp := e.do(t, "POST", "/admin/api/clipboard/files", strings.NewReader("payload"),
		map[string]string{"X-File-Name": "a%20b.txt"})
	if resp.StatusCode != 201 {
		t.Fatalf("POST file: %d", resp.StatusCode)
	}
	var f clipboard.File
	json.NewDecoder(resp.Body).Decode(&f)
	if f.Name != "a b.txt" {
		t.Fatalf("name = %q", f.Name)
	}
	if s := e.state(t); len(s.Files) != 1 || s.Files[0].ID != f.ID {
		t.Fatalf("files = %+v", s.Files)
	}

	get := e.do(t, "GET", "/admin/api/clipboard/files/"+f.ID, nil, nil)
	body, _ := io.ReadAll(get.Body)
	if get.StatusCode != 200 || string(body) != "payload" {
		t.Fatalf("download: %d %q", get.StatusCode, body)
	}
	if del := e.do(t, "DELETE", "/admin/api/clipboard/files/"+f.ID, nil, nil); del.StatusCode != 204 {
		t.Fatalf("DELETE: %d", del.StatusCode)
	}
	if again := e.do(t, "GET", "/admin/api/clipboard/files/"+f.ID, nil, nil); again.StatusCode != 404 {
		t.Fatalf("GET after delete: %d", again.StatusCode)
	}
}

func TestUploadTooLarge(t *testing.T) {
	e := newClipServer(t)
	defer func(u, x int64) { maxUpload, maxText = u, x }(maxUpload, maxText)
	maxUpload, maxText = 10, 10

	if resp := e.do(t, "POST", "/admin/api/clipboard/files", strings.NewReader(strings.Repeat("a", 11)),
		map[string]string{"X-File-Name": "big"}); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("file over cap: %d, want 413", resp.StatusCode)
	}
	if resp := e.do(t, "PUT", "/admin/api/clipboard/text", strings.NewReader(strings.Repeat("a", 11)), nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("text over cap: %d, want 413", resp.StatusCode)
	}
	if s := e.state(t); len(s.Files) != 0 || s.Text != "" {
		t.Errorf("something was stored: %+v", s)
	}
}

func TestDownloadUnicodeName(t *testing.T) {
	e := newClipServer(t)
	resp := e.do(t, "POST", "/admin/api/clipboard/files", strings.NewReader("x"),
		map[string]string{"X-File-Name": "relat%C3%B3rio%20%C3%A7.pdf"})
	var f clipboard.File
	json.NewDecoder(resp.Body).Decode(&f)
	get := e.do(t, "GET", "/admin/api/clipboard/files/"+f.ID, nil, nil)
	cd := get.Header.Get("Content-Disposition")
	if !strings.Contains(cd, "filename*=UTF-8''relat%C3%B3rio%20%C3%A7.pdf") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
}

func TestClipboardEventsOnChange(t *testing.T) {
	e := newClipServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/admin/api/clipboard/events", nil)
	req.AddCookie(e.cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	events := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, "event: ") {
				events <- line
			}
		}
	}()

	select {
	case ev := <-events:
		if ev != "event: clip" {
			t.Fatalf("first event %q", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event on connect")
	}

	e.do(t, "PUT", "/admin/api/clipboard/text", strings.NewReader("hi"), nil)
	select {
	case ev := <-events:
		if ev != "event: clip" {
			t.Fatalf("second event %q", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event after a change")
	}
}
