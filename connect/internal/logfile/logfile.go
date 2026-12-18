// Package logfile provides a small append-only log sink whose file can be
// reopened after wbstack rotates it (rename + SIGUSR1).
package logfile

import (
	"fmt"
	"os"
	"sync"
)

// Writer appends to a single log file. Writes are serialised so a log line
// is never split between the old and the reopened file.
type Writer struct {
	path    string
	mu      sync.Mutex
	file    *os.File
	signals chan os.Signal
}

// Open opens path in append mode and reopens it whenever the process
// receives SIGUSR1, the signal wbstack sends after renaming the file during
// log rotation. An empty path returns a Writer that passes through to
// stderr without owning a file. When the file cannot be opened the returned
// Writer falls back to stderr and err is set.
func Open(path string) (*Writer, error) {
	w := &Writer{path: path}
	err := w.open()
	if err != nil {
		w.path = ""
	}
	w.signals = notifyReopen()
	go func() {
		for range w.signals {
			if err := w.Reopen(); err != nil {
				fmt.Fprintf(os.Stderr, "log reopen failed: %v\n", err)
			}
		}
	}()
	return w, err
}

func (w *Writer) open() error {
	if w.path == "" {
		return nil
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	w.file = f
	return nil
}

// Reopen closes the current file and opens path again, so writes continue
// in the freshly created file after a rename-based rotation. On error the
// previous file stays in use.
func (w *Writer) Reopen() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.path == "" {
		return nil
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if w.file != nil {
		_ = w.file.Close()
	}
	w.file = f
	return nil
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return os.Stderr.Write(p)
	}
	return w.file.Write(p)
}

// Close stops watching for reopen signals and closes the file, if any.
func (w *Writer) Close() error {
	stopReopen(w.signals)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
