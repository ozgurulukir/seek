package cmd

import (
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The service install/stop/status commands exec systemctl, launchctl, and
// schtasks. These tests confine every writer to a temp HOME (all path
// helpers derive from os.UserHomeDir) and put fake control executables on
// PATH, so the platform-mutating code paths run end to end without touching
// the host. Everything is guarded to linux: the stubs are extensionless
// #!/bin/sh scripts resolved through PATH, and Windows only resolves
// executables by PATHEXT extension — an extensionless `schtasks` stub cannot
// shadow the real schtasks.exe there, so the test would drive the host's
// Task Scheduler. On linux the prepended PATH entry always wins, and
// stubBinDir fails the test if it does not.

func requiresLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("stubbed service control requires GOOS linux, host is %s", runtime.GOOS)
	}
}

// stubBinDir writes fake control executables into a directory prepended to
// PATH. Each stub appends its argv (space-joined, one line per invocation)
// to a sibling .calls file and exits with the nth entry of $FAKE_EXIT_SEQ
// (n = invocation count so far, 1-based) when that variable is set, else
// $FAKE_EXIT (default 0), so tests can assert both the invoked subcommands
// and scripted per-call failure branches.
func stubBinDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		calls := filepath.Join(dir, name+".calls")
		script := "#!/bin/sh\n" +
			"printf '%s\\n' \"$*\" >> '" + calls + "'\n" +
			"n=$(wc -l < '" + calls + "')\n" +
			"code=$(echo $FAKE_EXIT_SEQ | awk -v n=\"$n\" '{ if (n <= NF) print $n }')\n" +
			"if [ -n \"$code\" ]; then exit \"$code\"; fi\n" +
			"exit ${FAKE_EXIT:-0}\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Refuse to run against a real system tool: every lookup the commands
	// make must resolve to the stub just written.
	for _, name := range names {
		if got, err := exec.LookPath(name); err != nil || got != filepath.Join(dir, name) {
			t.Fatalf("%s resolves to %q (%v), want the stub in %s", name, got, err, dir)
		}
	}
	return dir
}

func confineHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func testServiceBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "seek-test-bin")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// readCalls returns one entry per stub invocation, argv space-joined.
func readCalls(t *testing.T, dir, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name+".calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	// run may fail the test mid-way, so restore through Cleanup as well.
	t.Cleanup(func() { os.Stdout = old })
	run()
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	r.Close()
	return string(out)
}

func TestStartLinuxServiceInstallsUnitsAndEnables(t *testing.T) {
	requiresLinux(t)
	home := confineHome(t)
	stubs := stubBinDir(t, "systemctl")
	bin := testServiceBinary(t)

	if err := startLinuxService(bin, 900); err != nil {
		t.Fatalf("startLinuxService: %v", err)
	}

	service := readFileForTest(t, filepath.Join(home, ".config", "systemd", "user", "seek.service"))
	if !strings.Contains(service, `ExecStart="`+bin+`" sync`) {
		t.Errorf("service unit = %q, want the quoted binary", service)
	}
	logP := filepath.Join(home, ".cache", "seek", "service.log")
	if !strings.Contains(service, "append:"+logP) {
		t.Errorf("service unit = %q, want the log path", service)
	}
	timer := readFileForTest(t, filepath.Join(home, ".config", "systemd", "user", "seek.timer"))
	if !strings.Contains(timer, "OnUnitActiveSec=900s") {
		t.Errorf("timer unit = %q, want the interval", timer)
	}
	calls := readCalls(t, stubs, "systemctl")
	if len(calls) != 2 || calls[0] != "--user daemon-reload" || calls[1] != "--user enable --now seek.timer" {
		t.Errorf("systemctl calls = %v, want daemon-reload then enable --now seek.timer", calls)
	}
}

func TestStartLinuxServiceSurfacesDaemonReloadFailure(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "systemctl")
	t.Setenv("FAKE_EXIT", "1")

	err := startLinuxService(testServiceBinary(t), 900)
	if err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("startLinuxService = %v, want the daemon-reload failure", err)
	}
}

// TestStartLinuxServiceSurfacesEnableFailure covers the arm where the units
// are written and daemon-reload succeeds but enable --now fails: without this
// surfacing, start would print success while the timer never runs.
func TestStartLinuxServiceSurfacesEnableFailure(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "systemctl")
	t.Setenv("FAKE_EXIT_SEQ", "0 1")

	err := startLinuxService(testServiceBinary(t), 900)
	if err == nil || !strings.Contains(err.Error(), "systemctl enable seek.timer") {
		t.Fatalf("startLinuxService = %v, want the enable failure after a clean daemon-reload", err)
	}
}

func TestStartDarwinServiceInstallsPlistAndBootstraps(t *testing.T) {
	requiresLinux(t)
	home := confineHome(t)
	stubs := stubBinDir(t, "launchctl")
	bin := testServiceBinary(t)

	if err := startDarwinService(bin, 900); err != nil {
		t.Fatalf("startDarwinService: %v", err)
	}

	plist := readFileForTest(t, plistPath())
	if !strings.Contains(plist, "<string>"+serviceLabel+"</string>") {
		t.Errorf("plist = %q, want the label", plist)
	}
	if !strings.Contains(plist, bin) {
		t.Errorf("plist = %q, want the binary path", plist)
	}
	logP := filepath.Join(home, ".cache", "seek", "service.log")
	if !strings.Contains(plist, "<key>StandardOutPath</key>") || !strings.Contains(plist, logP) {
		t.Errorf("plist = %q, want StandardOutPath pointing at %s", plist, logP)
	}
	wantBootstrap := "bootstrap gui/" + strconv.Itoa(os.Getuid()) + " " + plistPath()
	wantBootout := "bootout gui/" + strconv.Itoa(os.Getuid()) + " " + plistPath()
	calls := readCalls(t, stubs, "launchctl")
	if len(calls) != 2 || calls[0] != wantBootout || calls[1] != wantBootstrap {
		t.Errorf("launchctl calls = %v, want %q then %q", calls, wantBootout, wantBootstrap)
	}
}

// TestStartDarwinServiceEscapesPlistStrings treats the plist as a document
// rather than text: a binary path with XML specials must still parse, and
// the command must come back exactly as rendered.
func TestStartDarwinServiceEscapesPlistStrings(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")
	bin := filepath.Join(t.TempDir(), "R&D <seek>")

	if err := startDarwinService(bin, 900); err != nil {
		t.Fatalf("startDarwinService: %v", err)
	}

	var plist struct {
		Strings []string `xml:"dict>array>string"`
	}
	if err := xml.Unmarshal([]byte(readFileForTest(t, plistPath())), &plist); err != nil {
		t.Fatalf("parse plist: %v", err)
	}
	if len(plist.Strings) != 3 || plist.Strings[2] != "'"+bin+"' sync" {
		t.Fatalf("ProgramArguments = %q, want the shell-quoted binary", plist.Strings)
	}
}

func TestStartDarwinServiceSurfacesBootstrapFailure(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")
	t.Setenv("FAKE_EXIT", "1")

	err := startDarwinService(testServiceBinary(t), 900)
	if err == nil || !strings.Contains(err.Error(), "launchctl bootstrap") {
		t.Fatalf("startDarwinService = %v, want the bootstrap failure (a failed bootout is tolerated)", err)
	}
}

// TestStartDarwinServiceSurfacesBootstrapFailureAfterCleanBootout pins that
// the bootstrap failure surfaces even when the preceding bootout succeeded —
// the tolerated-failure arm must not swallow the mandatory one behind it.
func TestStartDarwinServiceSurfacesBootstrapFailureAfterCleanBootout(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")
	t.Setenv("FAKE_EXIT_SEQ", "0 1")

	err := startDarwinService(testServiceBinary(t), 900)
	if err == nil || !strings.Contains(err.Error(), "launchctl bootstrap") {
		t.Fatalf("startDarwinService = %v, want the bootstrap failure after a clean bootout", err)
	}
}

func TestStartWindowsServiceSchedulesTask(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "schtasks")
	bin := testServiceBinary(t)

	if err := startWindowsService(bin, 900); err != nil {
		t.Fatalf("startWindowsService: %v", err)
	}

	calls := readCalls(t, stubs, "schtasks")
	if len(calls) != 1 {
		t.Fatalf("schtasks calls = %v, want exactly one /Create", calls)
	}
	if !strings.Contains(calls[0], "/TN "+windowsTask) {
		t.Errorf("schtasks argv = %q, want the task name", calls[0])
	}
	action := "/TR " + escapeWindowsArg(bin) + " sync"
	if !strings.Contains(calls[0], action) {
		t.Errorf("schtasks argv = %q, want the escaped action %q", calls[0], action)
	}
}

// TestStartWindowsServiceSurfacesCreateFailure covers the /Create failure
// arm: without this surfacing, start would print success while the task was
// never scheduled.
func TestStartWindowsServiceSurfacesCreateFailure(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "schtasks")
	t.Setenv("FAKE_EXIT", "1")

	err := startWindowsService(testServiceBinary(t), 900)
	if err == nil || !strings.Contains(err.Error(), "schtasks create") {
		t.Fatalf("startWindowsService = %v, want the schtasks create failure", err)
	}
}

func TestServiceStopLinuxDisablesAndRemovesUnits(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "systemctl")

	dir := systemdDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	timerPath := filepath.Join(dir, "seek.timer")
	servicePath := filepath.Join(dir, "seek.service")
	for _, path := range []string{timerPath, servicePath} {
		if err := os.WriteFile(path, []byte("unit"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := (&ServiceStopCmd{}).Run(nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	calls := readCalls(t, stubs, "systemctl")
	if len(calls) != 2 || calls[0] != "--user disable --now seek.timer" || calls[1] != "--user daemon-reload" {
		t.Errorf("systemctl calls = %v, want disable then daemon-reload", calls)
	}
	for _, path := range []string{timerPath, servicePath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists after stop (%v)", path, err)
		}
	}
}

func TestServiceStopLinuxJoinsFailures(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "systemctl")
	t.Setenv("FAKE_EXIT", "1")

	err := (&ServiceStopCmd{}).Run(nil)
	if err == nil || !strings.Contains(err.Error(), "systemctl disable seek.timer") {
		t.Fatalf("stop = %v, want the joined disable failure", err)
	}
}

func TestServiceStopLinuxWithNothingInstalledFails(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "systemctl")
	t.Setenv("FAKE_EXIT", "4")

	// Linux stop never probes for an installation; the disable on a missing
	// unit is the failure signal, so a never-installed stop errors instead of
	// reporting success.
	if err := (&ServiceStopCmd{}).Run(nil); err == nil {
		t.Error("linux stop with nothing installed = nil, want the disable failure")
	}
}

func TestServiceStatusLinuxNotActive(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "systemctl")
	t.Setenv("FAKE_EXIT", "3")

	out := captureStdout(t, func() {
		if err := (&ServiceStatusCmd{}).Run(nil); err != nil {
			t.Errorf("status = %v, want nil", err)
		}
	})
	if !strings.Contains(out, "not active") {
		t.Errorf("status output = %q, want the not-active hint", out)
	}
}

func TestServiceStartCmdClampsInterval(t *testing.T) {
	requiresLinux(t)
	home := confineHome(t)
	stubBinDir(t, "systemctl")

	cmd := &ServiceStartCmd{Interval: 30}
	if err := cmd.Run(nil); err != nil {
		t.Fatalf("start: %v", err)
	}
	timer := readFileForTest(t, filepath.Join(home, ".config", "systemd", "user", "seek.timer"))
	if !strings.Contains(timer, "OnUnitActiveSec=60s") {
		t.Errorf("timer unit = %q, want the clamped 60s interval", timer)
	}
}

func TestRunLaunchctlRejectsNullByte(t *testing.T) {
	if _, err := runLaunchctl("bootout", "gui/0\x00/evil"); err == nil || !strings.Contains(err.Error(), "null byte") {
		t.Fatalf("runLaunchctl = %v, want a null-byte rejection", err)
	}
}

func TestStopDarwinServiceRemovesPlist(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "launchctl")
	path := plistPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stopErr error
	out := captureStdout(t, func() { stopErr = stopDarwinService() })
	if stopErr != nil {
		t.Fatalf("stopDarwinService: %v", stopErr)
	}
	want := []string{fmt.Sprintf("bootout gui/%d %s", os.Getuid(), path)}
	if calls := readCalls(t, stubs, "launchctl"); !slices.Equal(calls, want) {
		t.Errorf("launchctl calls = %v, want %v", calls, want)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("plist still exists after stop: %v", err)
	}
	if !strings.Contains(out, "Service stopped and removed.") {
		t.Errorf("output = %q, want the stopped confirmation", out)
	}
}

func TestStopDarwinServiceToleratesBootoutNotLoaded(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")
	t.Setenv("FAKE_EXIT", "3")
	path := plistPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stopErr error
	out := captureStdout(t, func() { stopErr = stopDarwinService() })
	if stopErr != nil {
		t.Fatalf("stopDarwinService: %v", stopErr)
	}
	// Exit 3 means the service was already not loaded: no WARN, and the
	// stale plist is still cleaned up.
	if strings.Contains(out, "WARN") {
		t.Errorf("output = %q, want no WARN for the already-not-loaded case", out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("plist still exists after stop: %v", err)
	}
	if !strings.Contains(out, "Service stopped and removed.") {
		t.Errorf("output = %q, want the stopped confirmation", out)
	}
}

func TestStopDarwinServiceWarnsOnBootoutFailure(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")
	t.Setenv("FAKE_EXIT", "1")
	path := plistPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stopErr error
	out := captureStdout(t, func() { stopErr = stopDarwinService() })
	if stopErr != nil {
		t.Fatalf("stopDarwinService: %v", stopErr)
	}
	if !strings.Contains(out, "WARN: launchctl bootout") {
		t.Errorf("output = %q, want a WARN naming the bootout failure", out)
	}
}

func TestStopDarwinServiceNotInstalled(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "launchctl")

	var stopErr error
	out := captureStdout(t, func() { stopErr = stopDarwinService() })
	if stopErr != nil {
		t.Fatalf("stopDarwinService: %v", stopErr)
	}
	if calls := readCalls(t, stubs, "launchctl"); calls != nil {
		t.Errorf("launchctl calls = %v, want none for an uninstalled service", calls)
	}
	if !strings.Contains(out, "Service not installed.") {
		t.Errorf("output = %q, want the not-installed notice", out)
	}
}

func TestStopWindowsServiceDeletesTask(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "schtasks")

	var stopErr error
	out := captureStdout(t, func() { stopErr = stopWindowsService() })
	if stopErr != nil {
		t.Fatalf("stopWindowsService: %v", stopErr)
	}
	calls := readCalls(t, stubs, "schtasks")
	if len(calls) != 2 {
		t.Fatalf("schtasks calls = %v, want /Query then /Delete", calls)
	}
	if !strings.Contains(calls[0], "/Query") || !strings.Contains(calls[0], "/TN "+windowsTask) {
		t.Errorf("first call = %q, want the /Query probe", calls[0])
	}
	if !strings.Contains(calls[1], "/Delete") || !strings.Contains(calls[1], "/TN "+windowsTask) {
		t.Errorf("second call = %q, want the /Delete", calls[1])
	}
	if !strings.Contains(out, "Service stopped and removed from Task Scheduler.") {
		t.Errorf("output = %q, want the stopped confirmation", out)
	}
}

// TestStopWindowsServiceSurfacesDeleteFailure covers the arm where /Query
// finds the task but /Delete fails: the service keeps running, so stop must
// report the failure instead of printing success.
func TestStopWindowsServiceSurfacesDeleteFailure(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "schtasks")
	t.Setenv("FAKE_EXIT_SEQ", "0 1")

	err := stopWindowsService()
	if err == nil || !strings.Contains(err.Error(), "schtasks delete") {
		t.Fatalf("stopWindowsService = %v, want the schtasks delete failure after a clean /Query", err)
	}
}

func TestStopWindowsServiceNotInstalled(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "schtasks")
	t.Setenv("FAKE_EXIT", "1")

	var stopErr error
	out := captureStdout(t, func() { stopErr = stopWindowsService() })
	if stopErr != nil {
		t.Fatalf("stopWindowsService: %v", stopErr)
	}
	calls := readCalls(t, stubs, "schtasks")
	if len(calls) != 1 {
		t.Fatalf("schtasks calls = %v, want only the /Query probe", calls)
	}
	if !strings.Contains(out, "Service not installed.") {
		t.Errorf("output = %q, want the not-installed notice", out)
	}
}

func TestStatusWindowsServiceQueriesTask(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "schtasks")

	var statusErr error
	out := captureStdout(t, func() { statusErr = statusWindowsService() })
	if statusErr != nil {
		t.Fatalf("statusWindowsService: %v", statusErr)
	}
	if !strings.Contains(out, "Service status (Windows Task Scheduler):") {
		t.Errorf("output = %q, want the status header", out)
	}
}

func TestStatusWindowsServiceNotInstalled(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "schtasks")
	t.Setenv("FAKE_EXIT", "1")

	var statusErr error
	out := captureStdout(t, func() { statusErr = statusWindowsService() })
	if statusErr != nil {
		t.Fatalf("statusWindowsService: %v", statusErr)
	}
	if !strings.Contains(out, "Service not installed in Task Scheduler. Run: seek service start") {
		t.Errorf("output = %q, want the not-installed notice", out)
	}
}

func TestStatusLinuxServiceActive(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "systemctl")

	var statusErr error
	out := captureStdout(t, func() { statusErr = statusLinuxService() })
	if statusErr != nil {
		t.Fatalf("statusLinuxService: %v", statusErr)
	}
	if strings.Contains(out, "not active") {
		t.Errorf("output = %q, want the active path", out)
	}
}

func TestStatusDarwinServiceRunning(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubs := stubBinDir(t, "launchctl")
	path := plistPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var statusErr error
	out := captureStdout(t, func() { statusErr = statusDarwinService() })
	if statusErr != nil {
		t.Fatalf("statusDarwinService: %v", statusErr)
	}
	if !strings.Contains(out, "Service running.") || !strings.Contains(out, "Plist:") || !strings.Contains(out, "Log:") {
		t.Errorf("output = %q, want the running report with plist and log paths", out)
	}
	want := []string{fmt.Sprintf("print gui/%d/%s", os.Getuid(), serviceLabel)}
	if calls := readCalls(t, stubs, "launchctl"); !slices.Equal(calls, want) {
		t.Errorf("launchctl calls = %v, want %v", calls, want)
	}
}

func TestStatusDarwinServiceInstalledNotRunning(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")
	t.Setenv("FAKE_EXIT", "1")
	path := plistPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var statusErr error
	out := captureStdout(t, func() { statusErr = statusDarwinService() })
	if statusErr != nil {
		t.Fatalf("statusDarwinService: %v", statusErr)
	}
	if !strings.Contains(out, "Service installed but not running.") {
		t.Errorf("output = %q, want the installed-but-not-running report", out)
	}
}

func TestStatusDarwinServiceNotInstalled(t *testing.T) {
	requiresLinux(t)
	confineHome(t)
	stubBinDir(t, "launchctl")

	var statusErr error
	out := captureStdout(t, func() { statusErr = statusDarwinService() })
	if statusErr != nil {
		t.Fatalf("statusDarwinService: %v", statusErr)
	}
	if !strings.Contains(out, "Service not installed. Run: seek service start") {
		t.Errorf("output = %q, want the not-installed notice", out)
	}
}
