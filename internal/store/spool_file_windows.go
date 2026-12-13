//go:build windows

package store

import "syscall"

// isProcessGone is unreachable on Windows (processAlive short-circuits);
// it exists so both builds share one signature.
func isProcessGone(err error) bool { return false }

// syscallSignalZero exists only so processAlive compiles on Windows; the
// Windows branch returns before probing.
const syscallSignalZero = syscall.Signal(0)
