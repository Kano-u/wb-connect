//go:build !unix

package logfile

import "os"

// notifyReopen returns a nil channel: the platform has no SIGUSR1, so the
// log file is never reopened.
func notifyReopen() chan os.Signal {
	return nil
}

// stopReopen is a no-op where notifyReopen returns a nil channel.
func stopReopen(ch chan os.Signal) {}
