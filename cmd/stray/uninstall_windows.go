//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// stopOthers ends every other process running exe, or the one an update moved
// aside to exe.old. Ending the
// scheduled task stops only conhost, not the daemon it started, and a running
// daemon keeps its files from being deleted.
func stopOthers(exe string) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	e := windows.ProcessEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID == uint32(os.Getpid()) || !strings.HasPrefix(strings.ToLower(windows.UTF16ToString(e.ExeFile[:])), strings.ToLower(filepath.Base(exe))) {
			continue
		}
		if err := stopIfRunning(e.ProcessID, exe); err != nil {
			return fmt.Errorf("process %d: %w", e.ProcessID, err)
		}
	}
	return nil
}

func stopIfRunning(pid uint32, exe string) error {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return nil // already gone, or another user's
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return nil
	}
	a, err1 := os.Stat(windows.UTF16ToString(buf[:n]))
	ours := false
	for _, p := range []string{exe, exe + ".old"} {
		b, err := os.Stat(p)
		ours = ours || err1 == nil && err == nil && os.SameFile(a, b)
	}
	if !ours {
		return nil // some other program of that name
	}
	if err := terminate(pid); errors.Is(err, fs.ErrPermission) {
		// Started in an Administrator window.
		if err := elevate("stop a daemon that runs as administrator", systemProgram("taskkill.exe"), "/F", "/PID", fmt.Sprint(pid)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if s, err := windows.WaitForSingleObject(h, 10_000); err != nil || s != windows.WAIT_OBJECT_0 {
		return errors.New("still running after 10 seconds")
	}
	return nil
}

func terminate(pid uint32) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil // just exited
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
}

// removeExe gets the running program out of its folder. Windows can't delete a
// running program but can move it, so it goes to the temp folder, where a
// short-lived cmd deletes it once this process has exited.
func removeExe(exe string) error {
	dir, err := os.MkdirTemp("", "stray-uninstall-")
	if err != nil {
		return err
	}
	old := filepath.Join(dir, "stray.exe")
	if err := os.Rename(exe, old); err != nil {
		// The temp folder is on another drive: leave it beside the original.
		_ = os.Remove(dir)
		dir, old = "", exe+".old"
		if err := os.Rename(exe, old); err != nil {
			return err
		}
	}
	// The paths go through the environment so cmd needs no quoting of ours.
	line := `/d /c ping -n 3 127.0.0.1 >nul & del /f /q "%STRAY_OLD_EXE%"`
	if dir != "" {
		line += ` & rmdir "%STRAY_OLD_DIR%"`
	}
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	cmd := exec.Command(comspec)
	cmd.Dir = os.TempDir() // not a folder that is about to be removed
	cmd.Env = append(os.Environ(), "STRAY_OLD_EXE="+old, "STRAY_OLD_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `cmd.exe ` + line,
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
	if err := cmd.Start(); err != nil {
		fmt.Printf("Delete %s yourself once this command has finished.\n", old)
	}
	return nil
}

// cleanPath takes dir off the user PATH, where install.ps1 may have put it,
// and removes the (empty) folder.
func cleanPath(_, dir string) (string, error) {
	_ = os.Remove(dir)
	return replaceUserPath(registry.CURRENT_USER, "Environment", dir, "")
}

// moveUserPath puts to where from is on the user PATH, if it's there.
func moveUserPath(from, to string) error {
	_, err := replaceUserPath(registry.CURRENT_USER, "Environment", from, to)
	return err
}

// environmentChanged makes Explorer read PATH again, so that new terminals get
// it without logging on again.
func environmentChanged() {
	const broadcast, settingChange, abortIfHung = 0xffff, 0x1a, 2
	env, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	_, _, _ = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(
		broadcast, settingChange, 0, uintptr(unsafe.Pointer(env)), abortIfHung, 2000, 0)
}

// replaceUserPath puts with in the place of dir, or takes dir off for "".
func replaceUserPath(root registry.Key, key, dir, with string) (string, error) {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE|registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	// Raw, so %VARIABLES% in other entries are written back unexpanded.
	old, typ, err := k.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var keep []string
	found := false
	for _, p := range strings.Split(old, ";") {
		full, err := registry.ExpandString(p)
		if err != nil {
			full = p
		}
		if p != "" && strings.EqualFold(strings.TrimRight(full, `\`), strings.TrimRight(dir, `\`)) {
			if !found && with != "" {
				keep = append(keep, with)
			}
			found = true
			continue
		}
		keep = append(keep, p)
	}
	if !found {
		return "", nil
	}
	set := k.SetStringValue
	if typ == registry.EXPAND_SZ {
		set = k.SetExpandStringValue
	}
	if err := set("Path", strings.Join(keep, ";")); err != nil {
		return "", err
	}
	environmentChanged()
	return "user environment", nil
}
