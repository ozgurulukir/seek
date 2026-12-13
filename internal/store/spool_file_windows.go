//go:build windows

package store

import (
	"errors"
	"math"

	"golang.org/x/sys/windows"
)

// stillActive is the GetExitCodeProcess result for a running process
// (STILL_ACTIVE); x/sys does not export it. A process that exited with
// code 259 is indistinguishable from a running one and its spool is
// never swept — an accepted fail-safe leak (never a live-backup loss).
const stillActive = 259

// probeProcessAlive reports whether pid denotes a running process.
// PROCESS_QUERY_LIMITED_INFORMATION is used because it succeeds for
// foreign-owned processes that a full query access would refuse. The
// fail-safe direction is conservative: only ERROR_INVALID_PARAMETER (no
// such process) and a non-STILL_ACTIVE exit code mean dead; every other
// error (access denied, a failed exit-code query) treats the pid as
// alive, so a live backup is never swept on a guess.
func probeProcessAlive(pid int) bool {
	if pid <= 0 || int64(pid) > math.MaxUint32 {
		// Not a possible Windows pid; stay conservative.
		return true
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	return code == stillActive
}
