//go:build unix

package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReopenOnSIGUSR1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service.log")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("before\n")); err != nil {
		t.Fatal(err)
	}
	rotated := path + ".1"
	if err := os.Rename(path, rotated); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := w.Write([]byte("after\n")); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), "after") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("log was not reopened after SIGUSR1")
		}
		time.Sleep(10 * time.Millisecond)
	}
	before, _ := os.ReadFile(rotated)
	if !strings.HasPrefix(string(before), "before\n") {
		t.Fatalf("rotated log lost its content: %q", before)
	}
}
