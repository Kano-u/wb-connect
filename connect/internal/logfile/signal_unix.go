//go:build unix

package logfile

import (
	"os"
	"os/signal"
	"syscall"
)

// notifyReopen delivers SIGUSR1, the signal wbstack sends after renaming
// the log file.
func notifyReopen() chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	return ch
}

// stopReopen undoes notifyReopen.
func stopReopen(ch chan os.Signal) {
	signal.Stop(ch)
}
