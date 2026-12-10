package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/ozgurulukir/seek/internal/agenthooks"
	"github.com/ozgurulukir/seek/internal/config"
)

const (
	serviceLabel = "io.github.ethan-huo.seek"
	windowsTask  = "SeekSync"
)

// plistText escapes the characters XML requires escaped inside element
// content. The plist interpolates the binary path and the log path into
// <string> elements, and a home directory may legitimately contain & < >.
func plistText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

var plistTemplate = template.Must(template.New("plist").Funcs(template.FuncMap{
	"shellQuote": agenthooks.ShellQuote,
	"plistText":  plistText,
}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{.Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/sh</string>
		<string>-c</string>
		<string>{{plistText (shellQuote .Binary)}} sync</string>
	</array>
	<key>StartInterval</key>
	<integer>{{.Interval}}</integer>
	<key>StandardOutPath</key>
	<string>{{plistText .LogPath}}</string>
	<key>StandardErrorPath</key>
	<string>{{plistText .LogPath}}</string>
	<key>RunAtLoad</key>
	<true/>
</dict>
</plist>
`))

// escapeWindowsArg quotes and escapes an argument string for Windows
// CommandLineToArgvW parsing.
func escapeWindowsArg(s string) string {
	if s == "" {
		return `""`
	}
	needsQuotes := strings.ContainsAny(s, " \t\n\v\"")
	if !needsQuotes {
		return s
	}

	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			backslashes++
		} else if c == '"' {
			b.WriteString(strings.Repeat("\\", backslashes*2+1))
			b.WriteByte('"')
			backslashes = 0
		} else {
			if backslashes > 0 {
				b.WriteString(strings.Repeat("\\", backslashes))
				backslashes = 0
			}
			b.WriteByte(c)
		}
	}
	if backslashes > 0 {
		b.WriteString(strings.Repeat("\\", backslashes*2))
	}
	b.WriteByte('"')
	return b.String()
}

// validateServiceBinaryPath rejects binary paths that cannot be embedded
// safely in a service definition. Control characters (NUL, CR, LF and the
// rest of C0/DEL) can break out of the quoting used by systemd, launchd and
// Task Scheduler; ordinary paths — including ones with spaces — are allowed.
func validateServiceBinaryPath(bin string) error {
	if strings.IndexFunc(bin, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) >= 0 {
		return fmt.Errorf("invalid service binary path %q: contains control characters", bin)
	}
	return nil
}

// validateServiceUnitPath adds the checks required by the systemd and
// launchd templates, which embed the binary inside a quoted field. Windows
// paths legitimately contain quotes escaped by escapeWindowsArg, so this
// stricter rule applies only to the unit/plist platforms. The percent check
// is defense in depth: systemd expands specifiers like %h and %s in
// ExecStart and append: paths, so a hostile-HOME path carrying one could
// splice system-derived values into the unit.
func validateServiceUnitPath(bin string) error {
	if err := validateServiceBinaryPath(bin); err != nil {
		return err
	}
	if i := strings.IndexRune(bin, '%'); i >= 0 {
		return fmt.Errorf("invalid service binary path %q: contains '%%'", bin)
	}
	if strings.ContainsRune(bin, '"') {
		return fmt.Errorf("invalid service binary path %q: contains a double quote", bin)
	}
	return nil
}

// validateServiceLogPath extends the binary rules to the log file the unit
// templates interpolate. systemd takes the StandardOutput/StandardError
// append: path verbatim and has no portable escape vocabulary, so those
// characters are rejected rather than escaped, like the binary checks — and
// like validateServiceUnitPath, percent is rejected because systemd expands
// specifiers in append: paths. The path is derived from the user's home
// directory, guarding the same hostile-HOME surface. Windows is
// intentionally untouched: the scheduled task embeds only the binary, never
// the log path.
func validateServiceLogPath(path string) error {
	if err := validateServiceBinaryPath(path); err != nil {
		return err
	}
	if i := strings.IndexFunc(path, func(r rune) bool {
		return r == '"' || r == '&' || r == '<' || r == '>' || r == '%'
	}); i >= 0 {
		return fmt.Errorf("invalid service log path %q: contains %q", path, rune(path[i]))
	}
	return nil
}

// windowsTaskAction renders the schtasks /TR action string for the sync
// task. Task Scheduler launches the action via CreateProcess, not cmd.exe,
// so a properly escaped argv is correct — routing through `cmd.exe /c` would
// expose the binary path to cmd metacharacter expansion (%VAR% expands even
// inside double quotes) and quote injection.
func windowsTaskAction(bin string) (string, error) {
	if err := validateServiceBinaryPath(bin); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s sync", escapeWindowsArg(bin)), nil
}

var systemdServiceTemplate = template.Must(template.New("systemdService").Parse(`[Unit]
Description=Seek periodic sync (including in-process embedding)
After=network.target

[Service]
Type=oneshot
ExecStart="{{.Binary}}" sync
StandardOutput=append:{{.LogPath}}
StandardError=append:{{.LogPath}}
`))

var systemdTimerTemplate = template.Must(template.New("systemdTimer").Parse(`[Unit]
Description=Run seek periodic sync (including in-process embedding)

[Timer]
OnBootSec=1min
OnUnitActiveSec={{.Interval}}s
Unit=seek.service

[Install]
WantedBy=timers.target
`))

type ServiceCmd struct {
	Start  ServiceStartCmd  `cmd:"" help:"Start periodic sync (with in-process embedding)"`
	Stop   ServiceStopCmd   `cmd:"" help:"Stop periodic sync service"`
	Status ServiceStatusCmd `cmd:"" help:"Show service status"`
}

type ServiceStartCmd struct {
	Interval int `short:"i" default:"3600" help:"Sync interval in seconds"`
}

type ServiceStopCmd struct{}

type ServiceStatusCmd struct{}

func plistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist")
}

func systemdDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user")
}

func logPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "seek", "service.log")
}

func seekBinary() (string, error) {
	bin := "seek"
	if exe, err := os.Executable(); err == nil && exe != "" {
		bin = exe
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			bin = real
		}
	} else if found, err := exec.LookPath("seek"); err == nil {
		bin = found
		if real, err := filepath.EvalSymlinks(found); err == nil {
			bin = real
		}
	}
	if err := validateServiceBinaryPath(bin); err != nil {
		return "", err
	}
	return bin, nil
}

func (c *ServiceStartCmd) Run(cfg *config.AppConfig) error {
	interval := c.Interval
	if interval < 60 {
		interval = 60
	}

	// The service log lives in the cache dir; the failure is surfaced rather
	// than discarded so install problems are not discovered only when the
	// service fails to write its log (review 2026-09-17 L18).
	logDir := filepath.Dir(logPath())
	if err := os.MkdirAll(logDir, config.DefaultDirPerms); err != nil {
		return fmt.Errorf("create cache dir %s: %w", logDir, err)
	}
	bin, err := seekBinary()
	if err != nil {
		return fmt.Errorf("resolve service binary: %w", err)
	}

	switch runtime.GOOS {
	case "windows":
		return startWindowsService(bin, interval)
	case "linux":
		return startLinuxService(bin, interval)
	case "darwin":
		return startDarwinService(bin, interval)
	default:
		return fmt.Errorf("unsupported operating system for background service: %s", runtime.GOOS)
	}
}

func startWindowsService(bin string, interval int) error {
	minutes := interval / 60
	if minutes < 1 {
		minutes = 1
	}
	trArg, err := windowsTaskAction(bin)
	if err != nil {
		return fmt.Errorf("invalid service binary path: %w", err)
	}
	out, err := exec.Command("schtasks", "/Create", "/F", "/SC", "MINUTE", "/MO", fmt.Sprintf("%d", minutes), "/TN", windowsTask, "/TR", trArg).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks create: %s (%w)", string(out), err)
	}
	fmt.Printf("Service scheduled via Windows Task Scheduler (every %d min)\n", minutes)
	fmt.Printf("  Task:   %s\n", windowsTask)
	fmt.Printf("  Binary: %s\n", bin)
	return nil
}

func startLinuxService(bin string, interval int) error {
	if err := validateServiceUnitPath(bin); err != nil {
		return fmt.Errorf("invalid service binary path: %w", err)
	}
	if err := validateServiceLogPath(logPath()); err != nil {
		return fmt.Errorf("invalid service log path: %w", err)
	}
	dir := systemdDir()
	if err := os.MkdirAll(dir, config.DefaultDirPerms); err != nil {
		return fmt.Errorf("create systemd user dir: %w", err)
	}

	servicePath := filepath.Join(dir, "seek.service")
	timerPath := filepath.Join(dir, "seek.timer")

	data := struct {
		Binary   string
		Interval int
		LogPath  string
	}{
		Binary:   bin,
		Interval: interval,
		LogPath:  logPath(),
	}

	var sBuf bytes.Buffer
	if err := systemdServiceTemplate.Execute(&sBuf, data); err != nil {
		return fmt.Errorf("render systemd service: %w", err)
	}
	if err := os.WriteFile(servicePath, sBuf.Bytes(), config.DefaultFilePerms); err != nil {
		return fmt.Errorf("write systemd service: %w", err)
	}

	var tBuf bytes.Buffer
	if err := systemdTimerTemplate.Execute(&tBuf, data); err != nil {
		return fmt.Errorf("render systemd timer: %w", err)
	}
	if err := os.WriteFile(timerPath, tBuf.Bytes(), config.DefaultFilePerms); err != nil {
		return fmt.Errorf("write systemd timer: %w", err)
	}

	// daemon-reload output is noise, but its failure must not vanish: the
	// enable below operates on a possibly stale unit cache
	// (review 2026-09-17 L21).
	if err := exec.Command("systemctl", "--user", "daemon-reload").Run(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	out, err := exec.Command("systemctl", "--user", "enable", "--now", "seek.timer").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl enable seek.timer: %s (%w)", string(out), err)
	}

	fmt.Printf("Service started via systemd user timer (every %ds)\n", interval)
	fmt.Printf("  Unit: %s\n", timerPath)
	fmt.Printf("  Log:  %s\n", logPath())
	return nil
}

func startDarwinService(bin string, interval int) error {
	if err := validateServiceUnitPath(bin); err != nil {
		return fmt.Errorf("invalid service binary path: %w", err)
	}
	if err := validateServiceLogPath(logPath()); err != nil {
		return fmt.Errorf("invalid service log path: %w", err)
	}
	path := plistPath()
	if err := os.MkdirAll(filepath.Dir(path), config.DefaultDirPerms); err != nil {
		return fmt.Errorf("create plist dir: %w", err)
	}

	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create plist: %w", err)
	}

	data := struct {
		Label    string
		Binary   string
		Interval int
		LogPath  string
	}{
		Label:    serviceLabel,
		Binary:   bin,
		Interval: interval,
		LogPath:  logPath(),
	}

	if err := plistTemplate.Execute(f, data); err != nil {
		f.Close()
		return fmt.Errorf("write plist: %w", err)
	}
	// A plist that fails to close (flush error) must not reach launchctl:
	// bootstrap would install a silently broken service definition.
	if err := f.Close(); err != nil {
		return fmt.Errorf("close plist: %w", err)
	}

	runLaunchctl("bootout", fmt.Sprintf("gui/%d", os.Getuid()), path)
	out, err := runLaunchctl("bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), path)
	if err != nil {
		return fmt.Errorf("launchctl bootstrap: %s (%w)", string(out), err)
	}

	fmt.Printf("Service started via launchd (every %ds)\n", interval)
	fmt.Printf("  Plist: %s\n", path)
	fmt.Printf("  Log:   %s\n", logPath())
	return nil
}

func (c *ServiceStopCmd) Run(cfg *config.AppConfig) error {
	switch runtime.GOOS {
	case "windows":
		return stopWindowsService()
	case "linux":
		return stopLinuxService()
	case "darwin":
		return stopDarwinService()
	default:
		return fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}
}

// The stop and status paths mirror the start convention of one
// platform-explicit function per GOOS, so the stub harness can drive every
// platform's control flow from any test host.

func stopWindowsService() error {
	if err := exec.Command("schtasks", "/Query", "/TN", windowsTask).Run(); err != nil {
		fmt.Println("Service not installed.")
		return nil
	}
	out, err := exec.Command("schtasks", "/Delete", "/F", "/TN", windowsTask).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks delete: %s (%w)", string(out), err)
	}
	fmt.Println("Service stopped and removed from Task Scheduler.")
	return nil
}

func stopLinuxService() error {
	dir := systemdDir()
	timerPath := filepath.Join(dir, "seek.timer")
	servicePath := filepath.Join(dir, "seek.service")

	// Join every failure instead of printing success regardless: a
	// service that could not be disabled or whose units could not be
	// removed KEEPS RUNNING (review 2026-09-17 L21).
	var errs []error
	if out, err := exec.Command("systemctl", "--user", "disable", "--now", "seek.timer").CombinedOutput(); err != nil {
		errs = append(errs, fmt.Errorf("systemctl disable seek.timer: %s (%w)", string(out), err))
	}
	if err := os.Remove(timerPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove %s: %w", timerPath, err))
	}
	if err := os.Remove(servicePath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove %s: %w", servicePath, err))
	}
	if err := exec.Command("systemctl", "--user", "daemon-reload").Run(); err != nil {
		errs = append(errs, fmt.Errorf("systemctl daemon-reload: %w", err))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}

	fmt.Println("Service stopped and systemd units removed.")
	return nil
}

func stopDarwinService() error {
	path := plistPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		fmt.Println("Service not installed.")
		return nil
	}

	out, err := runLaunchctl("bootout", fmt.Sprintf("gui/%d", os.Getuid()), path)
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 3 {
			// Already not loaded
		} else {
			fmt.Printf("  WARN: launchctl bootout: %s\n", string(out))
		}
	}

	_ = os.Remove(path)
	fmt.Println("Service stopped and removed.")
	return nil
}

func (c *ServiceStatusCmd) Run(cfg *config.AppConfig) error {
	switch runtime.GOOS {
	case "windows":
		return statusWindowsService()
	case "linux":
		return statusLinuxService()
	case "darwin":
		return statusDarwinService()
	default:
		return fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}
}

func statusWindowsService() error {
	out, err := exec.Command("schtasks", "/Query", "/TN", windowsTask, "/FO", "LIST").CombinedOutput()
	if err != nil {
		fmt.Println("Service not installed in Task Scheduler. Run: seek service start")
		return nil
	}
	fmt.Println("Service status (Windows Task Scheduler):")
	fmt.Println(strings.TrimSpace(string(out)))
	return nil
}

func statusLinuxService() error {
	out, err := exec.Command("systemctl", "--user", "status", "seek.timer").CombinedOutput()
	if err != nil {
		fmt.Println("Service not active. Run: seek service start")
		return nil
	}
	fmt.Println(strings.TrimSpace(string(out)))
	return nil
}

func statusDarwinService() error {
	path := plistPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		fmt.Println("Service not installed. Run: seek service start")
		return nil
	}

	_, err := runLaunchctl("print", fmt.Sprintf("gui/%d/%s", os.Getuid(), serviceLabel))
	if err != nil {
		fmt.Println("Service installed but not running.")
		fmt.Printf("  Plist: %s\n", path)
		return nil
	}

	fmt.Println("Service running.")
	fmt.Printf("  Plist: %s\n", path)
	fmt.Printf("  Log:   %s\n", logPath())
	return nil
}

func runLaunchctl(args ...string) ([]byte, error) {
	for _, arg := range args {
		if strings.ContainsRune(arg, '\x00') {
			return nil, fmt.Errorf("launchctl arg %q contains null byte", arg)
		}
	}
	return exec.Command("launchctl", args...).CombinedOutput()
}
