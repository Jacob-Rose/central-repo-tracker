package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Overridable in tests.
var (
	stdin       io.Reader = os.Stdin
	stdinIsTerm           = func() bool {
		fi, err := os.Stdin.Stat()
		return err == nil && fi.Mode()&os.ModeCharDevice != 0
	}
)

// stray add [path] [--privacy level] [-y]: add a folder (default: the current
// one) as a root, after showing what's in it and asking. `stray roots add` is the
// same thing with a required path.
func cmdAdd(ctx context.Context, st *agent.Store, args []string, pathRequired bool) error {
	usage := "usage: stray add [path] [--privacy meta|paths|stats] [-y]"
	if pathRequired {
		usage = "usage: stray roots add <path> [--privacy meta|paths|stats] [-y]"
	}
	level := proto.DefaultPrivacy
	yes := false
	var paths []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "-y", "--yes":
			yes = true
		case "--privacy":
			if i+1 >= len(args) {
				return fmt.Errorf("%s", usage)
			}
			l, err := proto.ParsePrivacyLevel(args[i+1])
			if err != nil {
				return err
			}
			level = l
			i++
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				return fmt.Errorf("unknown flag %s\n%s", a, usage)
			}
			paths = append(paths, a)
		}
	}
	if pathRequired && len(paths) == 0 {
		return fmt.Errorf("%s", usage)
	}

	target, err := resolveAddTarget(paths)
	if err != nil {
		return fmt.Errorf("%v\n%s", err, usage)
	}
	p, err := absPath(target)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", p)
	}

	roots, err := st.Roots()
	if err != nil {
		return err
	}
	for _, r := range roots {
		if r.Path == p {
			return fmt.Errorf("%s is already a root", p)
		}
		if within(p, r.Path) {
			return fmt.Errorf("%s is already tracked: it's inside the root %s", p, r.Path)
		}
	}

	// A root must be a git checkout or contain some: otherwise it's almost
	// certainly a typo or the wrong folder.
	repos := agent.Discover(ctx, []agent.Root{{Path: p, Privacy: level}}, st.Owners()).Checkouts
	if len(repos) == 0 {
		return fmt.Errorf("no git repositories in %s (a root must be a repo or a folder of repos)", p)
	}

	// Roots inside the new one are folded into it (the outer root would
	// govern them anyway); a different privacy level is kept as an override.
	var covered []agent.Root
	for _, r := range roots {
		if within(r.Path, p) {
			covered = append(covered, r)
		}
	}

	// Roots whose folder was deleted (or moved away) are dropped while we're
	// here; their checkouts are reported deleted by the next scan either way.
	var gone []agent.Root
	for _, r := range roots {
		if _, err := os.Stat(r.Path); err != nil && !agent.IsDenied(err) && !agent.RootMaybeOffline(r) {
			gone = append(gone, r)
		}
	}

	fmt.Printf("%s: %s\n", p, describeRepos(p, repos))
	fmt.Printf("  privacy %s", level)
	if mp := agent.RemovableMount(p); mp != "" {
		fmt.Printf(", on removable volume %s", mp)
	}
	fmt.Println()
	for _, c := range covered {
		note := ""
		if c.Privacy != level {
			note = fmt.Sprintf(" (its privacy %s stays, as an override)", c.Privacy)
		}
		fmt.Printf("  takes over the root %s%s\n", c.Path, note)
	}
	for _, r := range gone {
		fmt.Printf("  stops tracking %s (that folder no longer exists)\n", r.Path)
	}
	if !yes {
		ok, err := confirm("Track this folder?")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("Not added.")
			return nil
		}
	}

	uuid, mp := agent.EnsureVolume(p)
	if err := st.AddRoot(agent.Root{Path: p, Privacy: level, VolumeUUID: uuid, VolumeRoot: mp}); err != nil {
		return err
	}
	for _, c := range covered {
		if c.Privacy != level {
			if err := st.SetOverride(c.Path, c.Privacy); err != nil {
				return err
			}
		}
		if _, err := st.RemoveRoot(c.Path); err != nil {
			return err
		}
	}
	for _, r := range gone {
		if _, err := st.RemoveRoot(r.Path); err != nil {
			return err
		}
	}
	fmt.Printf("Added %s (privacy %s)\n", p, level)
	if uuid != "" {
		fmt.Printf("  Removable volume at %s: checkouts keep their identity on any computer.\n", mp)
	}
	return nil
}

// resolveAddTarget turns the positional arguments into one folder. No path,
// ".", or a literal "*" mean the current folder. When the shell expanded
// `stray add *` into the folder's entries, that also means the current folder
// (the confirmation that follows names it, so nothing happens by surprise).
func resolveAddTarget(paths []string) (string, error) {
	switch {
	case len(paths) == 0:
		return ".", nil
	case len(paths) == 1 && paths[0] == "*":
		return ".", nil
	case len(paths) == 1:
		return paths[0], nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for _, q := range paths {
		a, err := filepath.Abs(q)
		if err != nil || filepath.Dir(a) != cwd {
			return "", fmt.Errorf("one folder at a time")
		}
	}
	return ".", nil
}

// within reports whether p is strictly inside dir.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func describeRepos(root string, repos []agent.Found) string {
	rel := func(p string) string {
		n, err := filepath.Rel(root, p)
		if err != nil || strings.HasPrefix(n, "..") {
			return p
		}
		return n
	}
	var top, subs []string
	for _, r := range repos {
		if r.Super != "" {
			subs = append(subs, rel(r.Path))
		} else {
			top = append(top, rel(r.Path))
		}
	}
	const show = 6
	list := func(names []string) string {
		if len(names) > show {
			return fmt.Sprintf("%s, … and %d more", strings.Join(names[:show], ", "), len(names)-show)
		}
		return strings.Join(names, ", ")
	}
	var s string
	if len(top) == 1 && top[0] == "." {
		s = "a git repository"
	} else {
		s = fmt.Sprintf("%d git %s (%s)", len(top), plural(len(top), "repository", "repositories"), list(top))
	}
	if len(subs) > 0 {
		if len(subs) == 1 {
			s += fmt.Sprintf(", plus your submodule %s", subs[0])
		} else {
			s += fmt.Sprintf(", plus %d of your submodules (%s)", len(subs), list(subs))
		}
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func confirm(q string) (bool, error) {
	if !stdinIsTerm() {
		return false, fmt.Errorf("not a terminal: pass -y to go ahead without asking")
	}
	fmt.Printf("%s [y/N] ", q)
	line, err := readLine(stdin)
	if err != nil && line == "" {
		fmt.Println()
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// readLine reads one line and nothing past it, so a second question can follow.
func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				return string(line), nil
			}
			line = append(line, b[0])
		}
		if err != nil {
			return string(line), err
		}
	}
}
