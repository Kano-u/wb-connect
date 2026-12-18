package wbexec

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type testSSEEvent struct {
	event string
	id    string
	data  string
}

func readTestSSEEvent(br *bufio.Reader) (testSSEEvent, error) {
	var ev testSSEEvent
	var dataLines []string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return ev, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if ev.event == "" && ev.id == "" && len(dataLines) == 0 {
				continue
			}
			ev.data = strings.Join(dataLines, "\n")
			return ev, nil
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			ev.event = value
		case "id":
			ev.id = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
}

func mustReadSSEEvent(t *testing.T, br *bufio.Reader) testSSEEvent {
	t.Helper()
	ev, err := readTestSSEEvent(br)
	if err != nil {
		t.Fatalf("read SSE event: %v", err)
	}
	return ev
}

func TestJobLogsFollowStreamsAndResumes(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	created := createJob(t, s, map[string]any{
		"cmd": `printf 'first\n'; sleep 0.6; printf 'second\n'`,
	})
	resp, err := client.Get(ts.URL + "/__jobs/" + created.ID + "/logs?follow=1")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("follow status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type=%q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("Cache-Control=%q", cc)
	}
	br := bufio.NewReader(resp.Body)
	first := mustReadSSEEvent(t, br)
	if first.data != "first\n" || first.id != "6" {
		t.Fatalf("first event=%+v", first)
	}
	if meta, ok := s.jobs.get(created.ID); !ok || meta.terminal() {
		t.Fatalf("first output should arrive while job is still running: %+v", meta)
	}
	second := mustReadSSEEvent(t, br)
	if second.data != "second\n" || second.id != "13" {
		t.Fatalf("second event=%+v", second)
	}
	end := mustReadSSEEvent(t, br)
	if end.event != "end" || end.id != "13" {
		t.Fatalf("end event=%+v", end)
	}
	var endInfo jobEndEvent
	if err := json.Unmarshal([]byte(end.data), &endInfo); err != nil {
		t.Fatal(err)
	}
	if endInfo.Status != jobStatusSucceeded || endInfo.ExitCode == nil || *endInfo.ExitCode != 0 || endInfo.Offset != 13 {
		t.Fatalf("unexpected end event: %+v", endInfo)
	}
	resp.Body.Close()

	// Completed job replays from the file; offset query resumes mid-log.
	resp, err = client.Get(ts.URL + "/__jobs/" + created.ID + "/logs?follow=1&offset=6")
	if err != nil {
		t.Fatal(err)
	}
	br = bufio.NewReader(resp.Body)
	resumed := mustReadSSEEvent(t, br)
	if resumed.data != "second\n" || resumed.id != "13" {
		t.Fatalf("offset resume event=%+v", resumed)
	}
	end = mustReadSSEEvent(t, br)
	if end.event != "end" {
		t.Fatalf("offset resume end=%+v", end)
	}
	resp.Body.Close()

	// Last-Event-ID header resumes the same way.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/__jobs/"+created.ID+"/logs?follow=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", "6")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br = bufio.NewReader(resp.Body)
	resumed = mustReadSSEEvent(t, br)
	if resumed.data != "second\n" || resumed.id != "13" {
		t.Fatalf("Last-Event-ID resume event=%+v", resumed)
	}
	resp.Body.Close()
}

func TestJobLogsFollowDisconnectKeepsLoggingAndResumes(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	created := createJob(t, s, map[string]any{
		"cmd": `printf 'one\n'; sleep 0.6; printf 'two\n'`,
	})
	resp, err := client.Get(ts.URL + "/__jobs/" + created.ID + "/logs?follow=1")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	first := mustReadSSEEvent(t, br)
	if first.data != "one\n" || first.id != "4" {
		t.Fatalf("first event=%+v", first)
	}
	// Disconnect mid-stream: the job must keep running and the log must not be lost.
	resp.Body.Close()

	waitJobStatus(t, s, created.ID, jobStatusSucceeded)
	code, body := jobLogs(t, s, created.ID)
	if code != http.StatusOK || body != "one\ntwo\n" {
		t.Fatalf("log after disconnect code=%d body=%q", code, body)
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/__jobs/"+created.ID+"/logs?follow=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", first.id)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br = bufio.NewReader(resp.Body)
	resumed := mustReadSSEEvent(t, br)
	if resumed.data != "two\n" {
		t.Fatalf("resume after disconnect data=%q", resumed.data)
	}
	end := mustReadSSEEvent(t, br)
	if end.event != "end" {
		t.Fatalf("resume end=%+v", end)
	}
}

type blockingResponseWriter struct {
	header  http.Header
	hit     chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingResponseWriter() *blockingResponseWriter {
	return &blockingResponseWriter{
		header:  make(http.Header),
		hit:     make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }
func (w *blockingResponseWriter) WriteHeader(int)     {}
func (w *blockingResponseWriter) Flush()              {}
func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.hit) })
	<-w.release
	return len(p), nil
}

func TestJobLogsSlowClientDoesNotBlockJob(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	created := createJob(t, s, map[string]any{
		"cmd": `sleep 0.2; printf '%0100000d' 0 | tr 0 x`,
	})
	bw := newBlockingResponseWriter()
	req := httptest.NewRequest(http.MethodGet, "/__jobs/"+created.ID+"/logs?follow=1", nil)
	handlerDone := make(chan struct{})
	go func() {
		s.ServeHTTP(bw, req)
		close(handlerDone)
	}()
	released := false
	defer func() {
		if !released {
			close(bw.release)
		}
	}()

	select {
	case <-bw.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("follow handler never attempted to write")
	}
	// The client is blocked reading, but the job itself must finish and write
	// the complete log to disk.
	done := waitJobStatus(t, s, created.ID, jobStatusSucceeded)
	fi, err := os.Stat(done.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 100000 {
		t.Fatalf("log size=%d want 100000", fi.Size())
	}
	close(bw.release)
	released = true
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("follow handler did not finish after release")
	}
}

func TestJobLogsFollowErrorsAndCompatibility(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	created := createJob(t, s, map[string]any{"cmd": `printf 'raw\n'`})
	waitJobStatus(t, s, created.ID, jobStatusSucceeded)

	resp, err := client.Get(ts.URL + "/__jobs/" + created.ID + "/logs?follow=0")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") ||
		string(body) != "raw\n" {
		t.Fatalf("follow=0 status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	for _, path := range []string{
		"/__jobs/" + created.ID + "/logs?follow=1&offset=-1",
		"/__jobs/" + created.ID + "/logs?follow=1&offset=abc",
		"/__jobs/" + created.ID + "/logs?follow=1&offset=",
	} {
		resp, err = client.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status=%d want 400", path, resp.StatusCode)
		}
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/__jobs/"+created.ID+"/logs?follow=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", "bad")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid Last-Event-ID status=%d want 400", resp.StatusCode)
	}

	resp, err = client.Get(ts.URL + "/__jobs/job-doesnotexist/logs?follow=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing job follow status=%d want 404", resp.StatusCode)
	}
}
