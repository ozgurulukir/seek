//go:build !windows

package store

import (
	"errors"
	"os"
	"strings"
	"syscall"
)

// syscallSignalZero is the POSIX existence probe signal.
const syscallSignalZero = syscall.Signal(0)

// isProcessGone reports whether a signal-0 error means ESRCH (no such
// process). Any other error (EPERM for a foreign-owned process) means
// the process exists.
func isProcessGone(err error) bool {
	if errors.Is(err, syscall.ESRCH) {
		return true
	}
	// os.Process.Signal wraps a dead pid as ErrProcessDone ("process
	// already finished") instead of surfacing ESRCH on every platform.
	return errors.Is(err, os.ErrProcessDone) || os.IsNotExist(err) ||
		strings.Contains(err.Error(), "no such process")
}
