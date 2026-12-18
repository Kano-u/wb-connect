package wbexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	ssePollInterval  = 100 * time.Millisecond
	sseHeartbeat     = 15 * time.Second
	sseWriteTimeout  = 30 * time.Second
	sseReadChunkSize = 32 * 1024
)

type jobEndEvent struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exit_code"`
	TimedOut   bool   `json:"timed_out"`
	Offset     int64  `json:"offset"`
	FinishedAt string `json:"finished_at,omitempty"`
	Error      string `json:"error,omitempty"`
}

func followRequested(r *http.Request) bool {
	values, ok := r.URL.Query()["follow"]
	if !ok {
		return false
	}
	if len(values) == 0 || strings.TrimSpace(values[0]) == "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(values[0])) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseLogOffset(r *http.Request) (int64, error) {
	if values, ok := r.URL.Query()["offset"]; ok {
		raw := ""
		if len(values) > 0 {
			raw = strings.TrimSpace(values[0])
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return 0, apiErr(http.StatusBadRequest, "'offset' must be a non-negative integer")
		}
		return n, nil
	}
	if header := strings.TrimSpace(r.Header.Get("Last-Event-ID")); header != "" {
		n, err := strconv.ParseInt(header, 10, 64)
		if err != nil || n < 0 {
			return 0, apiErr(http.StatusBadRequest, "invalid Last-Event-ID header")
		}
		return n, nil
	}
	return 0, nil
}

func sseWrite(w http.ResponseWriter, rc *http.ResponseController, data []byte) error {
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	if _, err := w.Write(data); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func sseWriteEvent(w http.ResponseWriter, rc *http.ResponseController, id int64, event string, data []byte) error {
	var b strings.Builder
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	b.WriteString("id: ")
	b.WriteString(strconv.FormatInt(id, 10))
	b.WriteByte('\n')
	text := string(bytes.ToValidUTF8(data, []byte("\uFFFD")))
	for _, line := range strings.Split(text, "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return sseWrite(w, rc, []byte(b.String()))
}

func sseWriteComment(w http.ResponseWriter, rc *http.ResponseController, text string) error {
	return sseWrite(w, rc, []byte(": "+text+"\n\n"))
}

func (s *Server) handleJobLogsFollow(w http.ResponseWriter, r *http.Request, id string) {
	meta, ok := s.jobs.get(id)
	if !ok {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "job not found: " + id})
		return
	}
	offset, err := parseLogOffset(r)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	f, err := os.Open(meta.OutputPath)
	if err != nil {
		if os.IsNotExist(err) {
			s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "log not found for job: " + id})
			return
		}
		s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "cannot open job log"})
		return
	}
	defer f.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-store")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return
	}
	lastWrite := time.Now()

	buf := make([]byte, sseReadChunkSize)
	drain := func() error {
		for {
			if r.Context().Err() != nil {
				return r.Context().Err()
			}
			n, readErr := f.ReadAt(buf, offset)
			if n > 0 {
				if readErr != nil && !errors.Is(readErr, io.EOF) {
					return readErr
				}
				next := offset + int64(n)
				if err := sseWriteEvent(w, rc, next, "", buf[:n]); err != nil {
					return err
				}
				offset = next
				lastWrite = time.Now()
				if n < len(buf) {
					return nil
				}
				continue
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return readErr
			}
			return nil
		}
	}

	ticker := time.NewTicker(ssePollInterval)
	defer ticker.Stop()
	for {
		if err := drain(); err != nil {
			return
		}
		current, exists := s.jobs.get(id)
		if !exists {
			current = meta
			current.Status = jobStatusUnknown
		}
		meta = current
		if meta.terminal() {
			if err := drain(); err != nil {
				return
			}
			end := jobEndEvent{
				ID:         meta.ID,
				Status:     meta.Status,
				ExitCode:   meta.ExitCode,
				TimedOut:   meta.TimedOut,
				Offset:     offset,
				FinishedAt: meta.FinishedAt,
				Error:      meta.Error,
			}
			payload, _ := json.Marshal(end)
			_ = sseWriteEvent(w, rc, offset, "end", payload)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if time.Since(lastWrite) >= sseHeartbeat {
				if err := sseWriteComment(w, rc, "keepalive"); err != nil {
					return
				}
				lastWrite = time.Now()
			}
		}
	}
}
