package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Jacob-Rose/stray/internal/agent"
	"github.com/Jacob-Rose/stray/internal/update"
)

const uninstallUsage = "usage: stray uninstall [--purge | --keep-data] [-y] [--dry-run]"

const removeProgramCmd = "remove-program"

// uninstaller holds where things are, so tests can point it elsewhere.
type uninstaller struct {
	exe      string // the binary, symlinks resolved
	link     string // the command on PATH, when it's a symlink to exe
	state    string // agent.HomeDir
	userHome string
	log      string // the service's log file; "" when it logs to the journal

	stopService func() error // stops and removes the service
	removeExe   func(string) error
	// removeProgram deletes exe and files when that takes more rights than
	// this user has, or says how to.
	removeProgram func(exe string, files []string) error
	cleanPath     func(dir string) (where string, err error)
}

// stray uninstall: remove the service, git hooks, temporary files and stray itself.
// Saved data (tracked folders, settings, enrollment) goes only on a yes to a
// question of its own, or with --purge.
func cmdUninstall(ctx context.Context, args []string) error {
	if err := notSudo(); err != nil {
		return err
	}
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	state, err := agent.HomeDir()
	if err != nil {
		return err
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	u := uninstaller{
		exe: exe, state: state, userHome: userHome, log: installedService(userHome).log(userHome),
		stopService: func() error {
			if err := uninstallService(); err != nil {
				return err
			}
			return stopOthers(exe)
		},
		removeExe:     removeExe,
		removeProgram: removeProgram,
		cleanPath:     func(dir string) (string, error) { return cleanPath(userHome, dir) },
	}
	if p, err := exec.LookPath("stray"); err == nil {
		if r, err := filepath.EvalSymlinks(p); err == nil && r == exe && p != exe && p != update.Command(exe) {
			if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				u.link = p
			}
		}
	}
	return u.run(ctx, args)
}

func (u uninstaller) run(ctx context.Context, args []string) error {
	var purge, keep, yes, dry bool
	for _, a := range args {
		switch a {
		case "--purge":
			purge = true
		case "--keep-data":
			keep = true
		case "-y", "--yes":
			yes = true
		case "--dry-run", "-n":
			dry = true
		default:
			return errors.New(uninstallUsage)
		}
	}
	if purge && keep {
		return errors.New(uninstallUsage)
	}

	// Read what's needed from the database now: it may be deleted below.
	var markers []string
	var server string
	var roots int
	hasData := agent.HasData(u.state)
	if hasData {
		st, err := agent.OpenStore(u.state)
		if err == nil {
			server = st.Get("server_url")
			if rs, err := st.Roots(); err == nil {
				roots = len(rs)
			}
			markers, err = agent.MarkerFiles(ctx, st)
			st.Close()
		}
		if err != nil {
			fmt.Printf("Note: can't read the saved data (%v); agent tags in your repos will stay.\n", err)
		}
	}
	leftovers := u.leftovers()

	fmt.Println("This removes Stray from this machine:")
	fmt.Println("  the background service and global git hooks, if installed")
	fmt.Printf("  temporary files in %s\n", u.state)
	if u.log != "" {
		fmt.Printf("  the log %s\n", u.log)
	}
	fmt.Printf("  the program %s\n", u.exe)
	for _, f := range leftovers {
		fmt.Printf("              %s\n", f)
	}
	if errors.Is(update.Writable(filepath.Dir(u.exe)), fs.ErrPermission) {
		fmt.Println("  (deleting the program needs administrator rights: you'll be asked, or told how)")
	}
	fmt.Println("Your repositories, commits and files are not touched.")
	data := fmt.Sprintf("%s: %d tracked %s, settings", u.state, roots, plural(roots, "folder", "folders"))
	if server != "" {
		data += ", the connection to " + server
	}
	if len(markers) > 0 {
		data += fmt.Sprintf(", and %d agent %s in git folders", len(markers), plural(len(markers), "tag", "tags"))
	}
	if hasData {
		what := "you'll be asked about it"
		switch {
		case purge:
			what = "will be deleted"
		case keep || yes:
			what = "will be kept"
		}
		fmt.Printf("Saved data (%s):\n  %s\n", what, data)
	}
	if dry {
		fmt.Println("Dry run: nothing was changed.")
		return nil
	}

	// Ask everything before changing anything.
	if !yes {
		ok, err := confirm("Uninstall Stray?")
		if err != nil {
			return err
		}
		if !ok || ctx.Err() != nil {
			fmt.Println("Nothing was changed.")
			return nil
		}
		if hasData && !purge && !keep {
			if purge, err = confirm("Delete the saved data too? Keep it if you may install Stray again."); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			fmt.Println("Nothing was changed.")
			return nil
		}
	}

	// The service first: while it runs it uses, and could remake, the rest.
	// If it can't be stopped, stray stays so this can be run again.
	if err := u.stopService(); err != nil {
		return fmt.Errorf("couldn't stop the background service, so nothing else was removed: %w", err)
	}
	fmt.Println("Removed the background service.")

	var failed []error
	step := func(done string, err error) {
		if err != nil {
			failed = append(failed, err)
			fmt.Println("Failed:", err)
		} else {
			fmt.Println(done)
		}
	}
	step("Removed the git hooks.", removeHooks(ctx))
	step("Removed temporary files.", errors.Join(agent.RemoveTemp(u.state), u.removeLog()))
	if hasData && purge {
		var errs []error
		for _, m := range markers {
			errs = append(errs, removeFile(m))
		}
		step("Deleted the saved data.", errors.Join(append(errs, agent.RemoveData(u.state))...))
	}
	if len(failed) > 0 {
		return fmt.Errorf("not everything could be removed; Stray itself was kept so you can run stray uninstall again")
	}

	var errs []error
	for _, f := range leftovers {
		errs = append(errs, removeFile(f))
	}
	errs = append(errs, u.removeExe(u.exe))
	err := errors.Join(errs...)
	if errors.Is(err, fs.ErrPermission) {
		err = u.removeProgram(u.exe, leftovers)
	}
	if err != nil {
		return fmt.Errorf("everything else is gone, but the program couldn't be deleted: %w", err)
	}
	fmt.Printf("Deleted %s.\n", u.exe)

	// The installer may have put this folder on PATH. Other programs can live
	// there too (~/.local/bin), so the entry goes only when the folder is empty.
	dir := filepath.Dir(u.exe)
	if ents, err := os.ReadDir(dir); err == nil && len(ents) == 0 || os.IsNotExist(err) {
		if where, err := u.cleanPath(dir); err != nil {
			fmt.Printf("Couldn't take %s off your PATH: %v\n", dir, err)
		} else if where != "" {
			fmt.Printf("Took %s off your PATH (%s).\n", dir, where)
		}
	}

	if hasData && !purge {
		fmt.Printf("Kept your saved data in %s.\n", u.state)
	}
	if server != "" {
		fmt.Printf("The server still lists this machine: revoke it under Devices at %s if you're done with it.\n", server)
	}
	if p, err := exec.LookPath("stray"); err == nil {
		fmt.Printf("Another stray is still at %s.\n", p)
	}
	return nil
}

// leftovers are files next to the binary from interrupted or Windows updates,
// the stray command, and the symlink it was reached through.
func (u uninstaller) leftovers() []string {
	files := []string{u.exe + ".new", u.exe + ".old"}
	if c := update.Command(u.exe); c != "" {
		files = append(files, c)
	}
	if u.link != "" {
		files = append(files, u.link)
	}
	if ents, err := os.ReadDir(filepath.Dir(u.exe)); err == nil {
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".stray-update-") {
				files = append(files, filepath.Join(filepath.Dir(u.exe), e.Name()))
			}
		}
	}
	var out []string
	for _, f := range files {
		if fi, err := os.Lstat(f); err == nil && !fi.IsDir() {
			out = append(out, f)
		}
	}
	return out
}

func (u uninstaller) removeLog() error {
	if u.log == "" {
		return nil
	}
	if err := removeFile(u.log); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		_ = os.Remove(filepath.Dir(u.log)) // our own folder there; only when empty
	}
	return nil
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
