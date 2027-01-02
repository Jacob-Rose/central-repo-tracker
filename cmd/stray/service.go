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

type serviceNames struct {
	name  string // systemd unit, scheduled task, log
	label string // launchd
}

var service = serviceNames{"stray", "dev.stray.agent"}

func (n serviceNames) launchdTarget() string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), n.label) }

func (n serviceNames) installed(home string) bool {
	var file string
	switch runtime.GOOS {
	case "linux":
		file = n.systemdUnitPath(home)
	case "darwin":
		file = n.launchdPlistPath(home)
	case "windows":
		return taskExists(n.name)
	default:
		return false
	}
	_, err := os.Stat(file)
	return err == nil
}

// installedService is what the service on this machine is called: by its old
// name until finishRename has moved it.
func installedService(home string) serviceNames {
	if !service.installed(home) && oldService.installed(home) {
		return oldService
	}
	return service
}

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
  <key>Label</key><string>{{.Label}}</string>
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
	Label    string // launchd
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
	if to := update.NewName(exe); to != "" {
		if _, err := os.Stat(exe); os.IsNotExist(err) {
			exe = to // finishRename just renamed it
		}
	}
	d := svcData{Exe: exe, Label: service.label}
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
	if args[0] != "status" {
		if err := notSudo(); err != nil {
			return err
		}
	}
	if args[0] == "uninstall" {
		if err := uninstallService(); err != nil {
			return err
		}
		fmt.Println("Removed.")
		return nil
	}
	home, _ := os.UserHomeDir()
	if args[0] == "install" {
		// An older service would go on beside the new one.
		if renamed, err := finishRename(ctx); err != nil {
			return err
		} else if renamed {
			fmt.Println("Moved an older install over to the name stray.")
		}
	}
	d, err := serviceData()
	if err != nil {
		return err
	}
	n := service
	if args[0] == "status" {
		n = installedService(home)
	}
	d.Log = n.log(home)
	switch runtime.GOOS {
	case "linux":
		unit := n.systemdUnitPath(home)
		switch args[0] {
		case "install":
			if err := writeTemplate(unit, systemdUnit, d); err != nil {
				return err
			}
			if err := run("systemctl", "--user", "daemon-reload"); err != nil {
				return err
			}
			if err := run("systemctl", "--user", "enable", "--now", n.name); err != nil {
				return err
			}
			fmt.Printf("Installed %s and started it.\nLogs: journalctl --user -u %s -f\n", unit, n.name)
			fmt.Println("To keep it running while logged out: loginctl enable-linger $USER")
			return nil
		case "status":
			out, _ := exec.Command("systemctl", "--user", "status", "--no-pager", "-n", "5", n.name).CombinedOutput()
			fmt.Print(string(out))
			return nil
		}
	case "darwin":
		plist := n.launchdPlistPath(home)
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
			out, _ := exec.Command("launchctl", "print", n.launchdTarget()).CombinedOutput()
			fmt.Print(string(out))
			return nil
		}
	case "windows":
		switch args[0] {
		case "install":
			if err := createTask(n.name, d.Exe, d.Log); err != nil {
				return err
			}
			fmt.Printf("Installed scheduled task %q (runs at logon).\nLogs: %s\n", n.name, d.Log)
			if err := startTask(n.name, d.Exe, d.Log); err != nil {
				fmt.Printf("It couldn't be started now, and will start when you next log on: %v\n", err)
			}
			return nil
		case "status":
			out, _ := exec.Command("schtasks", "/Query", "/TN", n.name, "/V", "/FO", "LIST").CombinedOutput()
			fmt.Print(string(out))
			return nil
		}
	default:
		return fmt.Errorf("stray service isn't supported on %s; run stray daemon from your init system", runtime.GOOS)
	}
	return fmt.Errorf("usage: stray service install|uninstall|status")
}

func (n serviceNames) systemdUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", n.name+".service")
}

func (n serviceNames) launchdPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", n.label+".plist")
}

// log is the file the service logs to, or "" on Linux (the journal).
func (n serviceNames) log(home string) string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Logs", n.name+".log")
	case "windows":
		dir := os.Getenv("LOCALAPPDATA")
		if dir == "" {
			dir = home
		}
		return filepath.Join(dir, n.name, "daemon.log")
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
	if err := service.uninstall(home); err != nil {
		return err
	}
	if !oldService.installed(home) {
		return nil
	}
	return oldService.uninstall(home)
}

func (n serviceNames) uninstall(home string) error {
	switch runtime.GOOS {
	case "linux":
		unit := n.systemdUnitPath(home)
		_, statErr := os.Stat(unit)
		if err := run("systemctl", "--user", "disable", "--now", n.name); err != nil && statErr == nil {
			// Fine if it isn't running anyway, or there's no systemd here. With
			// no connection to the user's systemd (sudo, some SSH sessions)
			// there's no telling.
			if _, missing := exec.LookPath("systemctl"); missing == nil {
				out, _ := exec.Command("systemctl", "--user", "is-active", n.name).Output()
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
		if err := n.stopLaunchd(); err != nil {
			return err
		}
		return removeFile(n.launchdPlistPath(home))
	case "windows":
		if !taskExists(n.name) {
			return nil
		}
		_ = schtasks("/End", "/TN", n.name)
		return deleteTask(n.name)
	}
	return nil
}

// stopLaunchd unloads the launchd job, if loaded, and waits for the daemon to
// exit: bootout can return before that.
func (n serviceNames) stopLaunchd() error {
	target := n.launchdTarget()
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

// restartService restarts the background service so it picks up a newly
// installed binary. On Linux and macOS one that isn't running stays that way.
// Windows can't tell reliably whether ours runs (the daemon can outlive its
// task, and the task's status is translated), and it would start at the next
// logon anyway, so there an installed one always ends up running the new
// binary. hint is the command to run by hand if the restart fails, or "" when
// no service is installed.
func restartService() (restarted bool, hint string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, "", err
	}
	n := installedService(home)
	if !n.installed(home) {
		return false, "", nil
	}
	switch runtime.GOOS {
	case "linux":
		hint = "systemctl --user restart " + n.name
		if exec.Command("systemctl", "--user", "is-active", "--quiet", n.name).Run() != nil {
			return false, hint, nil
		}
		return true, hint, run("systemctl", "--user", "restart", n.name)
	case "darwin":
		hint = "launchctl kickstart -k " + n.launchdTarget()
		if exec.Command("launchctl", "print", n.launchdTarget()).Run() != nil {
			return false, "stray service install", nil
		}
		return true, hint, run("launchctl", "kickstart", "-k", n.launchdTarget())
	case "windows":
		hint = "stray service install"
		exe, err := update.Executable()
		if err != nil {
			return true, hint, err
		}
		if err := n.stop(home, exe); err != nil {
			return true, hint, err
		}
		return true, hint, n.start(home, exe)
	}
	return false, "", nil
}

// stop ends the service, which runs exe, and waits until it's gone.
func (n serviceNames) stop(_, exe string) error {
	switch runtime.GOOS {
	case "linux":
		return run("systemctl", "--user", "stop", n.name)
	case "darwin":
		return n.stopLaunchd()
	case "windows":
		_ = schtasks("/End", "/TN", n.name)
		// That ends only conhost; the daemon would go on.
		return stopOthers(exe)
	}
	return nil
}

func (n serviceNames) start(home, exe string) error {
	switch runtime.GOOS {
	case "linux":
		return run("systemctl", "--user", "start", n.name)
	case "darwin":
		return run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), n.launchdPlistPath(home))
	case "windows":
		return startTask(n.name, exe, n.log(home))
	}
	return nil
}
