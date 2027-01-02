package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
	"time"

	"github.com/Jacob-Rose/stray/internal/update"
)

// stray service: run `stray daemon` at login as the current user. No root, no
// system service: the agent only needs to read your own repos.

const serviceName = "repo-tracker"

var systemdUnit = template.Must(template.New("").Parse(`[Unit]
Description=Stray agent (watches your git checkouts)
After=network-online.target

[Service]
ExecStart={{.Exe}} daemon
Restart=on-failure
RestartSec=30
{{- range .Env}}
Environment={{.}}
{{- end}}
Nice=10
IOSchedulingClass=idle
MemoryHigh=200M

[Install]
WantedBy=default.target
`))

var launchdPlist = template.Must(template.New("").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>dev.repo-tracker.agent</string>
  <key>ProgramArguments</key>
  <array><string>{{.Exe}}</string><string>daemon</string><string>--log</string><string>{{.Log}}</string></array>
  {{- if .Env}}
  <key>EnvironmentVariables</key>
  <dict>{{range .EnvKV}}<key>{{.K}}</key><string>{{.V}}</string>{{end}}</dict>
  {{- end}}
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ProcessType</key><string>Background</string>
  <key>LowPriorityIO</key><true/>
  <key>Nice</key><integer>10</integer>
</dict>
</plist>
`))

type svcData struct {
	Exe, Log string
	Env      []string
	EnvKV    []struct{ K, V string }
}

func serviceData() (svcData, error) {
	exe, err := os.Executable()
	if err != nil {
		return svcData{}, err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	d := svcData{Exe: exe}
	// Carry over settings that change where state lives.
	for _, k := range []string{"STRAY_HOME", "XDG_STATE_HOME"} {
		if v := os.Getenv(k); v != "" {
			d.Env = append(d.Env, k+"="+v)
			d.EnvKV = append(d.EnvKV, struct{ K, V string }{k, v})
		}
	}
	return d, nil
}

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func cmdService(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: stray service install|uninstall|status")
	}
	if args[0] == "uninstall" {
		if err := uninstallService(); err != nil {
			return err
		}
		fmt.Println("Removed.")
		return nil
	}
	d, err := serviceData()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	d.Log = serviceLog(home)
	switch runtime.GOOS {
	case "linux":
		unit := systemdUnitPath(home)
		switch args[0] {
		case "install":
			if err := writeTemplate(unit, systemdUnit, d); err != nil {
				return err
			}
			if err := run("systemctl", "--user", "daemon-reload"); err != nil {
				return err
			}
			if err := run("systemctl", "--user", "enable", "--now", serviceName); err != nil {
				return err
			}
			fmt.Printf("Installed %s and started it.\nLogs: journalctl --user -u %s -f\n", unit, serviceName)
			fmt.Println("To keep it running while logged out: loginctl enable-linger $USER")
			return nil
		case "status":
			out, _ := exec.Command("systemctl", "--user", "status", "--no-pager", "-n", "5", serviceName).CombinedOutput()
			fmt.Print(string(out))
			return nil
		}
	case "darwin":
		plist := launchdPlistPath(home)
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		switch args[0] {
		case "install":
			_ = run("launchctl", "bootout", domain, plist)
			if err := writeTemplate(plist, launchdPlist, d); err != nil {
				return err
			}
			if err := run("launchctl", "bootstrap", domain, plist); err != nil {
				return err
			}
			fmt.Printf("Installed %s.\nLogs: %s\n", plist, d.Log)
			return nil
		case "status":
			out, _ := exec.Command("launchctl", "print", domain+"/dev.repo-tracker.agent").CombinedOutput()
			fmt.Print(string(out))
			return nil
		}
	case "windows":
		switch args[0] {
		case "install":
			if err := createTask(d.Exe, d.Log); err != nil {
				return err
			}
			_ = run("schtasks", "/Run", "/TN", serviceName)
			fmt.Printf("Installed scheduled task %q (runs at logon).\nLogs: %s\n", serviceName, d.Log)
			return nil
		case "status":
			out, _ := exec.Command("schtasks", "/Query", "/TN", serviceName, "/V", "/FO", "LIST").CombinedOutput()
			fmt.Print(string(out))
			return nil
		}
	default:
		return fmt.Errorf("rt service isn't supported on %s; run stray daemon from your init system", runtime.GOOS)
	}
	return fmt.Errorf("usage: stray service install|uninstall|status")
}

func systemdUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", serviceName+".service")
}

func launchdPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", "dev.repo-tracker.agent.plist")
}

// serviceLog is the file the service logs to, or "" on Linux (the journal).
func serviceLog(home string) string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Logs", "repo-tracker.log")
	case "windows":
		dir := os.Getenv("LOCALAPPDATA")
		if dir == "" {
			dir = home
		}
		return filepath.Join(dir, "repo-tracker", "daemon.log")
	}
	return ""
}

// uninstallService stops the service and removes it. It succeeds when there is
// none, and fails when one is installed but can't be stopped.
func uninstallService() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		unit := systemdUnitPath(home)
		_, statErr := os.Stat(unit)
		if err := run("systemctl", "--user", "disable", "--now", serviceName); err != nil && statErr == nil {
			// Fine if it isn't running anyway, or there's no systemd here. With
			// no connection to the user's systemd (sudo, some SSH sessions)
			// there's no telling.
			if _, missing := exec.LookPath("systemctl"); missing == nil {
				out, _ := exec.Command("systemctl", "--user", "is-active", serviceName).Output()
				switch strings.TrimSpace(string(out)) {
				case "inactive", "failed", "unknown":
				default:
					return err
				}
			}
		}
		if err := removeFile(unit); err != nil {
			return err
		}
		_ = run("systemctl", "--user", "daemon-reload")
	case "darwin":
		if err := stopLaunchd(); err != nil {
			return err
		}
		return removeFile(launchdPlistPath(home))
	case "windows":
		if exec.Command("schtasks", "/Query", "/TN", serviceName).Run() != nil {
			return nil // not installed
		}
		_ = run("schtasks", "/End", "/TN", serviceName)
		return run("schtasks", "/Delete", "/F", "/TN", serviceName)
	}
	return nil
}

// stopLaunchd unloads the launchd job, if loaded, and waits for the daemon to
// exit: bootout can return before that.
func stopLaunchd() error {
	target := fmt.Sprintf("gui/%d/dev.repo-tracker.agent", os.Getuid())
	bootErr := run("launchctl", "bootout", target)
	for i := 0; exec.Command("launchctl", "print", target).Run() == nil; i++ {
		if i == 50 {
			if bootErr != nil {
				return bootErr
			}
			return fmt.Errorf("%s is still running", target)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

// createTask makes or replaces the Windows logon task. conhost --headless
// (Windows 10 1809+) hides the window.
func createTask(exe, log string) error {
	tr := fmt.Sprintf(`conhost.exe --headless "%s" daemon --log "%s"`, exe, log)
	return run("schtasks", "/Create", "/F", "/TN", serviceName, "/SC", "ONLOGON", "/RL", "LIMITED", "/TR", tr)
}

func writeTemplate(path string, t *template.Template, d svcData) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	if err := t.Execute(&b, d); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// restartServiceIfRunning restarts the background service so it picks up a
// newly installed binary. It reports whether a restart was attempted; when
// the service isn't installed or isn't running, it does nothing. hint is the
// command to run by hand if the restart fails.
func restartServiceIfRunning() (restarted bool, hint string, err error) {
	switch runtime.GOOS {
	case "linux":
		hint = "systemctl --user restart " + serviceName
		if exec.Command("systemctl", "--user", "is-active", "--quiet", serviceName).Run() != nil {
			return false, hint, nil
		}
		return true, hint, run("systemctl", "--user", "restart", serviceName)
	case "darwin":
		target := fmt.Sprintf("gui/%d/dev.repo-tracker.agent", os.Getuid())
		hint = "launchctl kickstart -k " + target
		if exec.Command("launchctl", "print", target).Run() != nil {
			return false, hint, nil
		}
		return true, hint, run("launchctl", "kickstart", "-k", target)
	case "windows":
		hint = "schtasks /End /TN " + serviceName + " && schtasks /Run /TN " + serviceName
		out, qerr := exec.Command("schtasks", "/Query", "/TN", serviceName, "/FO", "CSV", "/NH").Output()
		if qerr != nil || !strings.Contains(string(out), "Running") {
			return false, hint, nil
		}
		_ = run("schtasks", "/End", "/TN", serviceName)
		// That ends only conhost; the old daemon would go on beside the new one.
		if exe, err := update.Executable(); err == nil {
			if err := stopOthers(exe); err != nil {
				return true, hint, err
			}
		}
		return true, hint, run("schtasks", "/Run", "/TN", serviceName)
	}
	return false, "", nil
}
