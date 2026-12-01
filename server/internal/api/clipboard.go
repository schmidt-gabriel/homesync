package api

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/schmidt-gabriel/homesync/server/internal/clipboard"
)

// Variables rather than constants so a test can exercise the limit without
// sending gigabytes.
var (
	maxUpload int64 = clipboard.MaxFile
	maxText   int64 = clipboard.MaxText
)

// clipChanged wakes every open Clipboard tab. The number only has to move:
// the page re-fetches the whole state on any event.
func (s *Server) clipChanged() {
	s.clipEvents.publish(s.clipRev.Add(1))
}

func (s *Server) handleClipboard(w http.ResponseWriter, r *http.Request) {
	text, err := s.clipboard.Text(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "cannot read clipboard")
		return
	}
	files, err := s.clipboard.Files()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "cannot list clipboard")
		return
	}
	var updated *time.Time
	if !text.UpdatedAt.IsZero() {
		updated = &text.UpdatedAt
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"text":            text.Text,
		"text_updated_at": updated,
		"files":           files,
		"rev":             s.clipRev.Load(),
	})
}

func tooLarge(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe) || errors.Is(err, clipboard.ErrTooLarge)
}

func (s *Server) handleClipboardText(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxText))
	if tooLarge(err) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "text is over the limit")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "cannot read body")
		return
	}
	if err := s.clipboard.SetText(r.Context(), string(body), time.Now()); err != nil {
		if tooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "text is over the limit")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal", "cannot save text")
		return
	}
	s.clipChanged()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleClipboardUpload(w http.ResponseWriter, r *http.Request) {
	// The browser sends the name percent-encoded: a header carries only
	// Latin-1, and most file names here are not.
	name := r.Header.Get("X-File-Name")
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	f, err := s.clipboard.PutFile(name, http.MaxBytesReader(w, r.Body, maxUpload), time.Now())
	if tooLarge(err) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "file is over the limit")
		return
	}
	if err != nil {
		slog.Warn("clipboard upload failed", "err", err)
		writeError(w, http.StatusBadRequest, "upload_failed", "upload did not complete")
		return
	}
	s.clipChanged()
	writeJSON(w, http.StatusCreated, f)
}

func (s *Server) handleClipboardDownload(w http.ResponseWriter, r *http.Request) {
	rc, f, err := s.clipboard.Open(r.PathValue("id"))
	if errors.Is(err, clipboard.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such clipboard file")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "cannot open file")
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", contentDisposition(f.Name))
	http.ServeContent(w, r, "", f.UploadedAt, rc)
}

// contentDisposition gives old clients an ASCII name and everyone else the
// real one (RFC 6266), so "relatório.pdf" does not download as "relat_rio.pdf".
func contentDisposition(name string) string {
	ascii := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	return `attachment; filename="` + ascii + `"; filename*=UTF-8''` +
		strings.ReplaceAll(url.PathEscape(name), "+", "%2B")
}

func (s *Server) handleClipboardDelete(w http.ResponseWriter, r *http.Request) {
	err := s.clipboard.Delete(r.PathValue("id"))
	if errors.Is(err, clipboard.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such clipboard file")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "cannot delete file")
		return
	}
	s.clipChanged()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleClipboardEvents(w http.ResponseWriter, r *http.Request) {
	serveSSE(w, r, s.clipEvents, "clip", func() (int64, bool) {
		return s.clipRev.Load(), true
	})
}
