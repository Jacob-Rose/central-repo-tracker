//go:build windows

package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/Jacob-Rose/stray/internal/update"
)

// Nothing here needs administrator rights on a normal install. They're needed
// only for what an administrator made earlier: a task created in an
// Administrator window, or a program in a folder like Program Files. Those
// steps are tried first, and when Windows refuses, elevate asks for the rights
// (the UAC prompt) for that one step.

// notSudo is for systems with sudo.
func notSudo() error { return nil }

func systemProgram(name string) string {
	if dir, err := windows.GetSystemDirectory(); err == nil {
		return filepath.Join(dir, name)
	}
	return name
}

// schtasks runs Task Scheduler's command. Its messages are translated, so what
// went wrong is told from the exit code: errors.Is works with fs.ErrPermission
// and fs.ErrNotExist.
func schtasks(args ...string) error {
	out, err := exec.Command(systemProgram("schtasks.exe"), append(args, "/HRESULT")...).CombinedOutput()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := uint32(exit.ExitCode()); code>>16 == 0x8007 { // a Win32 error
			err = syscall.Errno(code & 0xffff)
		}
	}
	return fmt.Errorf("schtasks %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
}

// taskExists also finds a task this user isn't allowed to see, which
// schtasks /Query can't tell from one that isn't there.
func taskExists(name string) bool {
	if schtasks("/Query", "/TN", name) == nil {
		return true
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion\Schedule\TaskCache\Tree\`+name, registry.QUERY_VALUE)
	if err == nil {
		k.Close()
	}
	return !errors.Is(err, fs.ErrNotExist)
}

// createTask makes or replaces the logon task.
func createTask(name, exe, log string) error {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "stray-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(taskXML(u.User.Sid.String(), exe, log))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	create := func() error { return schtasks("/Create", "/F", "/TN", name, "/XML", f.Name()) }
	err = create()
	if errors.Is(err, fs.ErrPermission) && taskExists(name) {
		// Made by an administrator. Only removing it needs their rights, and
		// the new one is this user's own.
		if err := deleteTask(name); err != nil {
			return err
		}
		err = create()
	}
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("Windows didn't let this account create a scheduled task; %s: %w", adminHint, err)
	}
	return err
}

// taskXML describes the task. Unlike schtasks /SC ONLOGON, which means anyone
// logging on and so takes an administrator, it starts only for this user.
// conhost --headless (Windows 10 1809+) hides the window.
func taskXML(sid, exe, log string) []byte {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	s := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Stray agent (watches your git checkouts)</Description></RegistrationInfo>
  <Triggers><LogonTrigger><UserId>` + esc(sid) + `</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author">
    <UserId>` + esc(sid) + `</UserId>
    <LogonType>InteractiveToken</LogonType>
    <RunLevel>LeastPrivilege</RunLevel>
  </Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author"><Exec>
    <Command>conhost.exe</Command>
    <Arguments>` + esc(fmt.Sprintf(`--headless "%s" daemon --log "%s"`, exe, log)) + `</Arguments>
  </Exec></Actions>
</Task>
`
	b := []byte{0xff, 0xfe}
	for _, c := range utf16.Encode([]rune(s)) {
		b = append(b, byte(c), byte(c>>8))
	}
	return b
}

// startTask starts the task now. One this user may not start is replaced by
// one they may.
func startTask(name, exe, log string) error {
	err := schtasks("/Run", "/TN", name)
	if errors.Is(err, fs.ErrPermission) {
		if err := createTask(name, exe, log); err != nil {
			return err
		}
		err = schtasks("/Run", "/TN", name)
	}
	return err
}

func deleteTask(name string) error {
	args := []string{"/Delete", "/F", "/TN", name}
	err := schtasks(args...)
	if errors.Is(err, fs.ErrPermission) {
		err = elevate("remove the background task an administrator created", systemProgram("schtasks.exe"), args...)
		if err == nil && taskExists(name) {
			err = errors.New("the background task is still there")
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

const adminHint = `open a terminal with "Run as administrator" and run this command again there`

// removeProgram deletes the program from a folder only administrators may
// change, by running removeProgramCmd as one.
func removeProgram(exe string, _ []string) error {
	return elevate("delete "+exe, exe, removeProgramCmd)
}

// removeProgramHere is removeProgramCmd. It takes no paths: it only ever
// deletes the program it is.
func removeProgramHere() error {
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	for _, f := range (uninstaller{exe: exe}).leftovers() {
		if err := removeFile(f); err != nil {
			return err
		}
	}
	if err := removeExe(exe); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(exe)) // only when empty
	return nil
}

// canPrompt reports whether someone is there to answer a UAC prompt: it would
// wait unseen behind an SSH session, a service or a script.
func canPrompt() bool {
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil || session == 0 {
		return false
	}
	return stdinIsTerm()
}

type shellExecuteInfo struct {
	size, mask              uint32
	hwnd                    uintptr
	verb, file, params, dir *uint16
	show                    int32
	instApp, idList         uintptr
	class                   *uint16
	classKey                uintptr
	hotKey                  uint32
	icon                    uintptr
	process                 windows.Handle
}

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// elevate runs program as administrator and waits for it. why completes "needs
// administrator rights to".
func elevate(why, program string, args ...string) error {
	if windows.GetCurrentProcessToken().IsElevated() {
		return fmt.Errorf("couldn't %s, even as administrator: %w", why, fs.ErrPermission)
	}
	if !canPrompt() {
		return fmt.Errorf("needs administrator rights to %s; %s: %w", why, adminHint, fs.ErrPermission)
	}
	fmt.Printf("Windows will ask for administrator rights, to %s.\n", why)

	runtime.LockOSThread() // for COM, which the shell may use
	defer runtime.UnlockOSThread()
	if windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE) == nil {
		defer windows.CoUninitialize()
	}
	const noCloseProcess, noAsync, noUI = 0x40, 0x100, 0x400
	e := shellExecuteInfo{mask: noCloseProcess | noAsync | noUI, show: windows.SW_HIDE}
	e.size = uint32(unsafe.Sizeof(e))
	for p, s := range map[**uint16]string{
		&e.verb: "runas", &e.file: program, &e.params: windows.ComposeCommandLine(args), &e.dir: systemProgram(""),
	} {
		u, err := windows.UTF16PtrFromString(s)
		if err != nil {
			return err
		}
		*p = u
	}
	if ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&e))); ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return fmt.Errorf("needs administrator rights to %s, and the prompt was declined", why)
		}
		return fmt.Errorf("couldn't get administrator rights to %s: %w", why, err)
	}
	defer windows.CloseHandle(e.process)
	if _, err := windows.WaitForSingleObject(e.process, windows.INFINITE); err != nil {
		return err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(e.process, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("couldn't %s as administrator: %s failed with code %d", why, filepath.Base(program), code)
	}
	return nil
}
