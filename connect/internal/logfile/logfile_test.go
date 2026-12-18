package logfile

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAppendAndReopenAfterRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("renaming an open file is not supported on windows")
	}
	path := filepath.Join(t.TempDir(), "service.log")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	rotated := path + ".1"
	if err := os.Rename(path, rotated); err != nil {
		t.Fatal(err)
	}
	if err := w.Reopen(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(rotated)
	after, _ := os.ReadFile(path)
	if string(before) != "first\n" || string(after) != "second\n" {
		t.Fatalf("rotated=%q current=%q", before, after)
	}
}

func TestEmptyPathWritesToStderr(t *testing.T) {
	r, pipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = pipe
	defer func() { os.Stderr = old }()

	w, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	if w.file != nil {
		t.Fatal("a writer without a path must not own a file")
	}
	if _, err := w.Write([]byte("to stderr\n")); err != nil {
		t.Fatal(err)
	}
	pipe.Close()
	data, _ := io.ReadAll(r)
	if string(data) != "to stderr\n" {
		t.Fatalf("stderr=%q", data)
	}
}

func TestOpenFailureFallsBackToStderr(t *testing.T) {
	w, err := Open(filepath.Join(t.TempDir(), "missing-dir", "service.log"))
	if err == nil {
		t.Fatal("expected an error for an unopenable log path")
	}
	if w.file != nil || w.path != "" {
		t.Fatal("fallback writer must pass through to stderr")
	}
	if err := w.Reopen(); err != nil {
		t.Fatalf("reopen on a stderr writer must be a no-op: %v", err)
	}
}
