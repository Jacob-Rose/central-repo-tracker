package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

func absPath(p string) (string, error) {
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(a); err == nil {
		return r, nil
	}
	return a, nil
}

func cmdRoots(st *agent.Store, args []string) error {
	if len(args) == 0 || args[0] == "list" {
		roots, err := st.Roots()
		if err != nil {
			return err
		}
		if len(roots) == 0 {
			fmt.Println("No roots yet. Add one with: rt roots add ~/code")
			return nil
		}
		for _, r := range roots {
			extra := ""
			if r.VolumeUUID != "" {
				extra = "  (removable volume " + r.VolumeRoot + ")"
			}
			if _, err := os.Stat(r.Path); err != nil {
				extra += "  [offline]"
			}
			fmt.Printf("%-6s %s%s\n", r.Privacy, r.Path, extra)
		}
		return nil
	}
	switch args[0] {
	case "add":
		if len(args) < 2 {
			return fmt.Errorf("usage: rt roots add <path> [--privacy meta|paths|stats]")
		}
		level := proto.DefaultPrivacy
		for i := 2; i < len(args); i++ {
			if args[i] == "--privacy" && i+1 < len(args) {
				l, err := proto.ParsePrivacyLevel(args[i+1])
				if err != nil {
					return err
				}
				level = l
				i++
			}
		}
		p, err := absPath(args[1])
		if err != nil {
			return err
		}
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", p)
		}
		uuid, mp := agent.EnsureVolume(p)
		if err := st.AddRoot(agent.Root{Path: p, Privacy: level, VolumeUUID: uuid, VolumeRoot: mp}); err != nil {
			return err
		}
		fmt.Printf("Added %s (privacy %s)\n", p, level)
		if uuid != "" {
			fmt.Printf("  Removable volume at %s: checkouts keep their identity on any computer.\n", mp)
		}
		return nil
	case "remove", "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: rt roots remove <path>")
		}
		p, err := absPath(args[1])
		if err != nil {
			return err
		}
		ok, err := st.RemoveRoot(p)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s is not a root", p)
		}
		fmt.Println("Removed", p)
		return nil
	}
	return fmt.Errorf("unknown roots command %q", args[0])
}

func cmdPrivacy(st *agent.Store, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: rt privacy <path> off|meta|paths|stats")
	}
	l, err := proto.ParsePrivacyLevel(args[1])
	if err != nil {
		return err
	}
	p, err := absPath(args[0])
	if err != nil {
		return err
	}
	if err := st.SetOverride(p, l); err != nil {
		return err
	}
	fmt.Printf("%s → %s\n", p, l)
	return nil
}

var configKeys = map[string]string{
	"hide_paths":    "1 = send only folder names, never full paths",
	"deny_extra":    "comma-separated extra deny patterns (e.g. *.sqlite,notes/*)",
	"path_hash_key": "when set, file paths are sent as HMACs (set the same key on all your machines)",
	"auto_update":   "off = the daemon won't install new releases by itself (default on)",
}

func cmdConfig(st *agent.Store, args []string) error {
	switch len(args) {
	case 0:
		keys := make([]string, 0, len(configKeys))
		for k := range configKeys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := st.Get(k)
			if k == "path_hash_key" && v != "" {
				v = "(set)"
			}
			fmt.Printf("%-14s %-12q %s\n", k, v, configKeys[k])
		}
		if s := st.Get("server_url"); s != "" {
			fmt.Printf("\nserver: %s (device %s)\n", s, st.Get("device_id"))
		}
		return nil
	case 1:
		fmt.Println(st.Get(args[0]))
		return nil
	default:
		if _, ok := configKeys[args[0]]; !ok {
			return fmt.Errorf("unknown key %q", args[0])
		}
		if args[1] == "" {
			return st.Unset(args[0])
		}
		return st.Set(args[0], args[1])
	}
}

func scanNow(ctx context.Context, st *agent.Store, enqueue bool) (*agent.ScanReport, error) {
	roots, err := st.Roots()
	if err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no roots configured; add one with: rt roots add <path>")
	}
	c, err := agent.NewCollector(st)
	if err != nil {
		return nil, err
	}
	return agent.FullScan(ctx, st, c, enqueue)
}

func cmdStatus(ctx context.Context, st *agent.Store, args []string) error {
	all := len(args) > 0 && (args[0] == "--all" || args[0] == "-a")
	rep, err := scanNow(ctx, st, false)
	if err != nil {
		return err
	}
	type row struct {
		s     *proto.Snapshot
		needs bool
	}
	var rows []row
	attention := 0
	names := map[string]string{}
	for _, r := range rep.Results {
		if r.Snapshot != nil {
			names[r.Snapshot.CheckoutKey] = r.Snapshot.Name
		}
	}
	shown := map[string]bool{}
	for _, r := range rep.Results {
		if r.Snapshot == nil {
			continue
		}
		n := needsAttention(r.Snapshot)
		if n {
			attention++
		}
		if all || n {
			rows = append(rows, row{r.Snapshot, n})
			shown[r.Snapshot.CheckoutKey] = true
		}
	}
	// Group linked worktrees under their main checkout.
	sort.SliceStable(rows, func(i, j int) bool { return groupKey(rows[i].s) < groupKey(rows[j].s) })

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "REPO\tBRANCH\tSTATE\tPATH")
	for _, r := range rows {
		name := r.s.Name
		if r.s.Kind == proto.KindLinkedWorktree {
			if shown[r.s.ParentKey] {
				name = "  └ " + name
			} else if p := names[r.s.ParentKey]; p != "" {
				name = p + " └ " + name
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, branchLabel(r.s), stateLabel(r.s), r.s.DisplayPath)
	}
	tw.Flush()
	fmt.Printf("\n%d checkouts, %d need attention", len(rep.Results), attention)
	if !all && attention < len(rep.Results) {
		fmt.Print(" (rt status --all shows everything)")
	}
	fmt.Println()
	for _, r := range rep.Discovery.Offline {
		fmt.Printf("offline root: %s\n", r.Path)
	}
	for _, err := range rep.Errors {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	return nil
}

func groupKey(s *proto.Snapshot) string {
	if s.Kind == proto.KindLinkedWorktree && s.ParentKey != "" {
		return s.ParentKey + "\x01" + s.Name
	}
	return s.CheckoutKey
}

func needsAttention(s *proto.Snapshot) bool {
	return s.Counts.Dirty() || s.Op != "" || s.Stash != nil || s.Error != "" ||
		(s.Upstream != nil && (s.Upstream.Ahead > 0 || s.Upstream.Gone)) ||
		(s.Upstream == nil && !s.Head.Detached && len(s.RepoHints.Remotes) > 0) ||
		(s.Worktree != nil && s.Worktree.Missing)
}

func branchLabel(s *proto.Snapshot) string {
	switch {
	case s.Head.Detached:
		return "(detached " + short(s.Head.OID) + ")"
	case s.Head.Unborn:
		return s.Head.Branch + " (no commits)"
	}
	return s.Head.Branch
}

func short(oid string) string {
	if len(oid) > 8 {
		return oid[:8]
	}
	return oid
}

func stateLabel(s *proto.Snapshot) string {
	var parts []string
	if s.Error != "" {
		return "⚠ error: " + s.Error
	}
	if s.Worktree != nil && s.Worktree.Missing {
		parts = append(parts, "⌀ directory missing")
	}
	if s.Op != "" {
		parts = append(parts, "⚠ "+s.Op+" in progress")
	}
	c := s.Counts
	var d []string
	if c.Conflicted > 0 {
		d = append(d, fmt.Sprintf("%d conflicted", c.Conflicted))
	}
	if c.Staged > 0 {
		d = append(d, fmt.Sprintf("%d staged", c.Staged))
	}
	if c.Unstaged > 0 {
		d = append(d, fmt.Sprintf("%d modified", c.Unstaged))
	}
	if c.Untracked > 0 {
		d = append(d, fmt.Sprintf("%d untracked", c.Untracked))
	}
	if c.Redacted > 0 {
		d = append(d, fmt.Sprintf("%d hidden", c.Redacted))
	}
	if len(d) > 0 {
		lbl := "● " + strings.Join(d, ", ")
		if s.DirtySince > 0 {
			lbl += " · " + age(s.DirtySince)
		}
		parts = append(parts, lbl)
	}
	if u := s.Upstream; u != nil {
		if u.Gone {
			parts = append(parts, "upstream gone")
		}
		if u.Ahead > 0 {
			parts = append(parts, fmt.Sprintf("↑%d unpushed", u.Ahead))
		}
		if u.Behind > 0 {
			parts = append(parts, fmt.Sprintf("↓%d", u.Behind))
		}
	} else if !s.Head.Detached && len(s.RepoHints.Remotes) > 0 {
		parts = append(parts, "branch not pushed")
	}
	if s.Stash != nil {
		parts = append(parts, fmt.Sprintf("≡ %d stash", s.Stash.Count))
	}
	if s.Worktree != nil && s.Worktree.Locked {
		parts = append(parts, "locked")
	}
	if len(parts) == 0 {
		return "✓ clean"
	}
	return strings.Join(parts, "  ")
}

func age(unix int64) string {
	d := time.Since(time.Unix(unix, 0))
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func cmdPreview(ctx context.Context, st *agent.Store, args []string) error {
	rep, err := scanNow(ctx, st, false)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	shown := 0
	for _, r := range rep.Results {
		if r.Snapshot == nil {
			continue
		}
		if len(args) > 0 && r.Snapshot.Name != args[0] {
			continue
		}
		if err := enc.Encode(r.Snapshot); err != nil {
			return err
		}
		if r.Refs != nil {
			if err := enc.Encode(r.Refs); err != nil {
				return err
			}
		}
		shown++
	}
	if shown == 0 {
		return fmt.Errorf("nothing to preview")
	}
	fmt.Fprintf(os.Stderr, "\n%d checkout(s). This is exactly what rt sends; nothing else leaves this machine.\n", shown)
	return nil
}
