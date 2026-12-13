package store

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// This file owns the on-disk naming and lifecycle of embedding-backup
// spool files: the "<db>.embedbak-<pid>-<random>" names, the private
// permissions, and the Open-time sweep of leftovers from crashed
// processes. A spool is process-local by design — restore happens in the
// same run that took the snapshot — so a leftover whose owning process is
// gone is dead weight, while a spool whose owner is still alive belongs
// to a concurrent reindex and must never be swept from under it.

// spoolRegistry tracks the spool files owned by live processes. The
// in-process set covers this process (including a second Open of the
// same database); the pid embedded in each file name covers other
// processes, so a concurrent `seek` opening the same index cannot delete
// another process's live backup.
type spoolRegistry struct {
	mu    sync.Mutex
	owned map[string]struct{}
}

var defaultSpoolRegistry = &spoolRegistry{owned: make(map[string]struct{})}

func newSpoolRegistry() *spoolRegistry {
	return &spoolRegistry{owned: make(map[string]struct{})}
}

// register records a spool path as owned by this process.
func (r *spoolRegistry) register(path string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owned == nil {
		r.owned = make(map[string]struct{})
	}
	r.owned[filepath.Clean(path)] = struct{}{}
}

// deregister drops a spool path without touching the file (the caller
// removes or replays it).
func (r *spoolRegistry) deregister(path string) {
	if r == nil || path == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.owned, filepath.Clean(path))
}

// isOwned reports whether path is owned by this process.
func (r *spoolRegistry) isOwned(path string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.owned[filepath.Clean(path)]
	return ok
}

// releaseOwned deregisters every path in other and removes the files:
// called when a Store closes, so a backup that was never consumed does
// not leak its spool (the reindex caller discards on success anyway).
func (r *spoolRegistry) releaseOwned(other *spoolRegistry) {
	if other == nil {
		return
	}
	other.mu.Lock()
	paths := make([]string, 0, len(other.owned))
	for p := range other.owned {
		paths = append(paths, p)
	}
	other.owned = make(map[string]struct{})
	other.mu.Unlock()
	for _, p := range paths {
		r.deregister(p)
		os.Remove(p)
	}
}

// spoolFileName builds the spool name for dbPath: the pid segment lets a
// later Open tell a live concurrent backup from a crash leftover.
func spoolFileName(dbPath string) string {
	return filepath.Base(dbPath) + spoolSuffix + strconv.Itoa(os.Getpid()) + "-*"
}

// spoolOwnerAlive reports whether the pid embedded in a spool name still
// denotes a live process. A name without a parseable pid (a legacy
// "<db>.embedbak-<random>" leftover from before pid tagging) has no
// provable owner and is treated as dead.
func spoolOwnerAlive(name string) bool {
	pid, ok := spoolOwnerPID(name)
	if !ok {
		return false
	}
	return processAlive(pid)
}

// spoolOwnerPID extracts the pid from "<db>.embedbak-<pid>-<random>".
func spoolOwnerPID(name string) (int, bool) {
	idx := strings.Index(name, spoolSuffix)
	if idx < 0 {
		return 0, false
	}
	rest := name[idx+len(spoolSuffix):]
	end := strings.Index(rest, "-")
	if end <= 0 {
		return 0, false
	}
	pid, err := strconv.Atoi(rest[:end])
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// hasProcessLivenessProbe reports whether processAlive can distinguish a
// dead pid from a live foreign one. POSIX signal-0 can; Windows has no
// portable equivalent, so pid-tagged spools are conservatively retained
// there (never swept by pid) rather than risking a live backup. Tests use
// this to assert the dead-pid sweep only where the probe exists, and
// assert conservative retention where it does not.
func hasProcessLivenessProbe() bool {
	return runtime.GOOS != "windows"
}

// processAlive reports pid liveness without signalling it: on POSIX a
// signal-0 probe distinguishes alive (nil or EPERM — the process exists
// but is owned by someone else) from gone (ESRCH); on Windows there is no
// portable probe, so every pid is treated as alive and stale spools are
// left for explicit cleanup rather than risking a live backup. A reused
// pid is indistinguishable from the original owner on both platforms;
// the consequence is bounded (a leftover file survives one more Open),
// never deletion of a live backup.
func processAlive(pid int) bool {
	if pid == os.Getpid() {
		return true
	}
	if runtime.GOOS == "windows" {
		return true
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 is the existence probe; on Unix FindProcess always
	// succeeds, so the error carries the verdict.
	err = proc.Signal(syscallSignalZero)
	if err == nil {
		return true
	}
	// EPERM means the process exists under another uid.
	return !isProcessGone(err)
}
