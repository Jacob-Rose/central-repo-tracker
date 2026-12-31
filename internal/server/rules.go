package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Settings with defaults, editable on the Settings page.
var settingDefaults = map[string]string{
	"dirty_warn_days":     "3",  // uncommitted work older than this → warn
	"dirty_alert_days":    "14", // … → alert
	"worktree_idle_hours": "24", // idle linked worktree with work → abandoned
	"stash_days":          "14",
	"device_stale_days":   "7",
	"worktree_sprawl":     "8", // worktrees per repo per device
	"public_url":          "",
	"webhook_secret":      "",
	"ci_token":            "",
	"forge_poll_minutes":  "15",
	"remote_sync_hours":   "12", // remotes may disagree this long before remotes_diverged
}

func (s *Server) setting(ctx context.Context, k string) string {
	if v := getSetting(ctx, s.DB, k); v != "" {
		return v
	}
	return settingDefaults[k]
}

func (s *Server) settingInt(ctx context.Context, k string) int {
	n, err := strconv.Atoi(s.setting(ctx, k))
	if err != nil {
		n, _ = strconv.Atoi(settingDefaults[k])
	}
	return n
}

// Item is one attention item as computed by the rules.
type Item struct {
	Rule        string
	Subject     string
	RepoID      int64
	Severity    string // info|warn|alert
	Title       string
	Detail      string
	Hint        string
	Fingerprint string
	UserID      int64 // whose copy or device it is about; 0 = the repo itself
}

type ruleCtx struct {
	now         time.Time
	dirtyWarn   time.Duration
	dirtyAlert  time.Duration
	idle        time.Duration
	stashAge    time.Duration
	deviceStale time.Duration
	sprawl      int
	repoNames   map[int64]string
	devices     map[string]Device
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// evaluate computes the current attention items from all checkouts.
func (s *Server) evaluate(ctx context.Context) ([]Item, error) {
	rc := ruleCtx{
		now:         time.Now(),
		dirtyWarn:   days(s.settingInt(ctx, "dirty_warn_days")),
		dirtyAlert:  days(s.settingInt(ctx, "dirty_alert_days")),
		idle:        time.Duration(s.settingInt(ctx, "worktree_idle_hours")) * time.Hour,
		stashAge:    days(s.settingInt(ctx, "stash_days")),
		deviceStale: days(s.settingInt(ctx, "device_stale_days")),
		sprawl:      s.settingInt(ctx, "worktree_sprawl"),
		repoNames:   map[int64]string{},
		devices:     map[string]Device{},
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, `+repoLabelSQL+`, archived_at FROM repos`)
	if err != nil {
		return nil, err
	}
	archived := map[int64]bool{} // archived projects raise nothing
	for rows.Next() {
		var id, arch int64
		var n string
		_ = rows.Scan(&id, &n, &arch)
		rc.repoNames[id] = n
		archived[id] = arch != 0
	}
	rows.Close()
	devs, err := s.loadDevices(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, d := range devs {
		rc.devices[d.ID] = d
	}
	all, err := s.loadCheckouts(ctx, 0, true)
	if err != nil {
		return nil, err
	}
	var cos []*Checkout
	for _, c := range all {
		if !archived[c.RepoID] {
			cos = append(cos, c)
		}
	}

	var items []Item
	wtCount := map[string]int{}
	devDirty := map[string]int{}
	for _, c := range cos {
		items = append(items, rc.checkoutRules(c)...)
		if c.Status == "live" && c.Kind == string(proto.KindLinkedWorktree) {
			wtCount[fmt.Sprintf("%s|%d", c.DeviceID, c.RepoID)]++
		}
		if c.Status != "deleted" && (c.Snap.Counts.Dirty() || upAhead(&c.Snap) > 0) {
			id, _ := c.lastSeenOn()
			devDirty[id]++
		}
	}
	for k, n := range wtCount {
		if n < rc.sprawl {
			continue
		}
		dev, repoS, _ := strings.Cut(k, "|")
		repoID, _ := strconv.ParseInt(repoS, 10, 64)
		items = append(items, Item{
			Rule: "worktree_sprawl", Subject: "repo:" + repoS + ":" + dev, RepoID: repoID, Severity: "info",
			Title:       fmt.Sprintf("%d worktrees of %s on %s", n, rc.repoNames[repoID], rc.devices[dev].Name),
			Detail:      "Agents leave worktrees behind. Clean ones are marked safe to remove.",
			Hint:        "git worktree remove <path>",
			Fingerprint: strconv.Itoa(n),
			UserID:      rc.devices[dev].UserID,
		})
	}
	items = append(items, s.ciRules(ctx, rc.repoNames)...)
	items = append(items, s.remoteRules(ctx, cos, rc.repoNames, rc.now)...)
	for id, d := range rc.devices {
		if n := devDirty[id]; n > 0 && rc.now.Sub(time.Unix(d.LastSeen, 0)) > rc.deviceStale {
			items = append(items, Item{
				Rule: "device_stale_work", Subject: "device:" + id, Severity: "warn",
				Title:  fmt.Sprintf("%s hasn't reported in %s and had unfinished work in %d checkout%s", d.Name, Age(d.LastSeen), n, plural(n, "", "s")),
				Detail: "Last known state is shown. Turn the machine on to refresh it.",
				UserID: d.UserID,
			})
		}
	}
	return slices.DeleteFunc(items, func(it Item) bool { return archived[it.RepoID] }), nil
}

func (rc *ruleCtx) checkoutRules(c *Checkout) []Item {
	s := &c.Snap
	subj := "checkout:" + itoa(c.subjectID())
	where := fmt.Sprintf("%s on %s", c.Name, c.DeviceName)
	if rn := rc.repoNames[c.RepoID]; rn != "" && rn != c.Name {
		where = fmt.Sprintf("%s (%s) on %s", rn, c.Name, c.DeviceName)
	}
	var out []Item
	add := func(rule, sev, title, detail, hint string) {
		out = append(out, Item{Rule: rule, Subject: subj, RepoID: c.RepoID, Severity: sev, Title: title,
			Detail: detail, Hint: hint, Fingerprint: stateFingerprint(s), UserID: c.UserID})
	}
	dirty := s.Counts.Dirty()
	ahead := upAhead(s)
	isWT := c.Kind == string(proto.KindLinkedWorktree)
	agentWT := isWT && c.AgentTool != ""

	if c.Status == "deleted" {
		// Gone from disk: only interesting if it had unsaved work that didn't
		// land on the default branch first, and only for a week.
		if (dirty || ahead > 0) && !c.Landed && rc.now.Sub(time.Unix(c.ObservedAt, 0)) < 7*24*time.Hour {
			title, detail, hint := deletedText(c)
			add("deleted_with_work", "alert", title+": "+where, detail, hint)
		}
		return out
	}
	if c.Status == "offline" {
		if dirty || ahead > 0 {
			add("offline_with_work", "info", "Unfinished work on an unplugged drive: "+where, workSummary(s), "")
		}
		return out
	}

	if s.Worktree != nil && s.Worktree.Missing {
		if dirty || ahead > 0 {
			add("worktree_missing_work", "alert", "Worktree directory is gone but had work: "+where,
				workSummary(s)+" at last report. Unpushed commits may still be on branch "+s.Head.Branch+" in the main repo.",
				"git branch --list "+s.Head.Branch)
		} else {
			add("worktree_missing", "info", "Stale worktree registration: "+where, "The directory no longer exists.", "git worktree remove "+c.Path)
		}
		return out
	}

	idleFor := rc.now.Sub(time.Unix(max(c.LastAct, c.ObservedAt-1), 0))
	if c.LastAct > 0 {
		idleFor = rc.now.Sub(time.Unix(c.LastAct, 0))
	}
	if isWT && (dirty || ahead > 0) && idleFor > rc.idle {
		sev := "warn"
		who := "Worktree"
		if agentWT {
			sev, who = "alert", c.AgentTool+" worktree"
		}
		add("worktree_abandoned", sev, fmt.Sprintf("%s idle for %s with unfinished work: %s", who, Age(c.LastAct), where),
			workSummary(s)+".", "cd "+c.Path+" && git status")
	} else if dirty && c.DirtySince > 0 {
		age := rc.now.Sub(time.Unix(c.DirtySince, 0))
		switch {
		case age > rc.dirtyAlert:
			add("dirty_long", "alert", fmt.Sprintf("Uncommitted for %s: %s", Age(c.DirtySince), where), dirtyText(s.Counts), "")
		case age > rc.dirtyWarn:
			add("dirty_long", "warn", fmt.Sprintf("Uncommitted for %s: %s", Age(c.DirtySince), where), dirtyText(s.Counts), "")
		}
	}

	if ahead > 0 && idleFor > 24*time.Hour {
		add("unpushed", "warn", fmt.Sprintf("%d unpushed commit%s on %s: %s", ahead, plural(ahead, "", "s"), s.Head.Branch, where), "", "git push")
	}
	if neverPushed(s, c.Base) && idleFor > 24*time.Hour {
		add("never_pushed", "warn", "Branch "+s.Head.Branch+" was never pushed: "+where, "", "git push -u origin "+s.Head.Branch)
	}
	if s.Upstream != nil && s.Upstream.Gone && (dirty || ahead > 0) {
		add("upstream_gone", "warn", "Upstream branch deleted but local work remains: "+where, s.Upstream.Ref+" no longer exists on the remote.", "")
	}
	if s.Op != "" && idleFor > 24*time.Hour {
		add("op_stuck", "warn", fmt.Sprintf("%s left in progress for %s: %s", s.Op, Age(c.LastAct), where), "", "git status")
	}
	if s.Stash != nil && s.Stash.OldestAt > 0 && rc.now.Sub(time.Unix(s.Stash.OldestAt, 0)) > rc.stashAge {
		add("old_stash", "info", fmt.Sprintf("%d stash entr%s, oldest %s: %s", s.Stash.Count, plural(s.Stash.Count, "y", "ies"), Age(s.Stash.OldestAt), where), "", "git stash list")
	}
	if lo := localOnlyExcludingHead(c); len(lo) > 0 && len(s.RepoHints.Remotes) > 0 {
		add("local_branches", "info", fmt.Sprintf("%d branch%s only on %s: %s", len(lo), plural(len(lo), "", "es"), c.DeviceName, rc.repoNames[c.RepoID]),
			strings.Join(lo, ", "), "")
	}
	if isWT && !dirty && ahead == 0 && s.Op == "" && s.Upstream != nil && !s.Upstream.Gone && (s.Worktree == nil || !s.Worktree.Locked) {
		add("worktree_clean", "info", "Safe to remove worktree: "+where, "Clean, and its branch is pushed.", "git worktree remove "+c.Path)
	}
	// One item for the forge furthest ahead of this checkout.
	var behind *ForgeCompare
	for _, f := range c.Forge {
		if f.Known && f.LocalBehind > 0 && (behind == nil || f.LocalBehind > behind.LocalBehind) {
			behind = f
		}
	}
	if f := behind; f != nil && !dirty {
		hint := "git pull"
		if s.Upstream == nil || s.Upstream.Remote != f.Remote {
			hint = "git pull " + f.Remote + " " + f.Branch
		}
		add("behind_forge", "info", fmt.Sprintf("%d commit%s on %s not pulled: %s", f.LocalBehind, plural(f.LocalBehind, "", "s"), hostOf(f.Forge), where), "", hint)
	}
	return out
}

// deletedText words the alert for a checkout that disappeared with unfinished
// work: what kind of folder it was, what was in it and when, where it was, and
// what can still be done. The detail has one fact per line.
func deletedText(c *Checkout) (title, detail, hint string) {
	s := &c.Snap
	dirty, ahead := s.Counts.Dirty(), upAhead(s) > 0
	isWT := c.Kind == string(proto.KindLinkedWorktree)

	what := "Checkout"
	switch {
	case isWT && s.Worktree != nil && s.Worktree.Ephemeral:
		what = "Temporary worktree"
	case isWT && c.AgentTool != "":
		what = c.AgentTool + " worktree"
	case isWT:
		what = "Worktree"
	}
	var work []string
	if dirty {
		work = append(work, "uncommitted changes")
	}
	if ahead {
		work = append(work, "unpushed commits")
	}
	title = what + " disappeared with " + strings.Join(work, " and ")

	at := "on branch " + s.Head.Branch
	switch {
	case s.Head.Branch == "" && s.OpBranch != "":
		at = "rebasing branch " + s.OpBranch
	case s.Head.Branch == "":
		at = "not on a branch"
	}
	if s.Head.OID != "" {
		at += ", at commit " + shortOID(s.Head.OID)
	}
	// Relative times: the server's time zone is rarely the reader's. ObservedAt
	// is when this state was first reported, not when the agent last looked.
	seen := "Last change reported " + Age(c.ObservedAt)
	if time.Since(time.Unix(c.ObservedAt, 0)) >= time.Minute {
		seen += " ago"
	}
	if d := c.UpdatedAt - c.ObservedAt; d >= 0 {
		seen += ", found missing " + gap(d) + " later"
	}
	lines := []string{workSummary(s) + "; " + at + ".", seen + "."}
	if c.Path != "" {
		lines = append(lines, "Was at "+c.Path)
	}

	// A worktree's commits and staged files are stored in its main checkout,
	// so they outlive it for a while. Anything else went with the folder.
	next := ""
	if ahead {
		if isWT && s.Head.OID != "" {
			next = "The commits should still be in the main checkout: the command below, run there, puts them on a branch. "
			hint = "git branch recovered-" + shortOID(s.Head.OID) + " " + s.Head.OID
		} else {
			next = "The commits are lost unless another copy has them. "
		}
	}
	if dirty {
		if isWT && s.Counts.Staged > 0 {
			next += "Staged files may still be recoverable with git fsck --lost-found in the main checkout; other uncommitted changes can't be restored from here. "
			if hint == "" {
				hint = "git fsck --lost-found"
			}
		} else {
			next += "Uncommitted changes can't be restored from here. "
		}
	}
	lines = append(lines, next+"If this work was saved somewhere else, dismiss this.")
	return title, strings.Join(lines, "\n"), hint
}

// gap renders a duration in seconds: "under a minute", "2m", "3h", "4d".
func gap(sec int64) string {
	switch {
	case sec < 60:
		return "under a minute"
	case sec < 3600:
		return fmt.Sprintf("%dm", sec/60)
	case sec < 48*3600:
		return fmt.Sprintf("%dh", sec/3600)
	default:
		return fmt.Sprintf("%dd", sec/86400)
	}
}

func localOnlyExcludingHead(c *Checkout) []string {
	var out []string
	for _, b := range c.LocalOnlyBranches() {
		if b != c.Snap.Head.Branch {
			out = append(out, b)
		}
	}
	return out
}

func workSummary(s *proto.Snapshot) string {
	var p []string
	if d := dirtyText(s.Counts); d != "" {
		p = append(p, d)
	}
	if a := upAhead(s); a > 0 {
		p = append(p, fmt.Sprintf("%d unpushed commit%s", a, plural(a, "", "s")))
	}
	if len(p) == 0 {
		return "No changes"
	}
	return strings.Join(p, ", ")
}

func stateFingerprint(s *proto.Snapshot) string {
	h, _ := s.StateHash()
	if len(h) > 16 {
		return h[:16]
	}
	return h
}

// syncAttention stores the evaluated items: opens new ones, refreshes existing
// ones, and resolves ones that no longer apply. A dismissed item stays hidden
// until its fingerprint (the checkout's state) changes. Returns newly opened
// or re-surfaced items (for notifications).
func (s *Server) syncAttention(ctx context.Context, items []Item) ([]Item, error) {
	now := time.Now().Unix()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	type open struct {
		id          int64
		fingerprint string
		dismissed   bool
	}
	existing := map[string]open{}
	rows, err := tx.QueryContext(ctx, `SELECT id, rule, subject, fingerprint, dismissed FROM attention_items WHERE resolved_at IS NULL`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var o open
		var rule, subj string
		var dis int
		if err := rows.Scan(&o.id, &rule, &subj, &o.fingerprint, &dis); err != nil {
			rows.Close()
			return nil, err
		}
		o.dismissed = dis == 1
		existing[rule+"\x00"+subj] = o
	}
	rows.Close()

	var fresh []Item
	seen := map[string]bool{}
	for _, it := range items {
		k := it.Rule + "\x00" + it.Subject
		if seen[k] {
			continue
		}
		seen[k] = true
		if o, ok := existing[k]; ok {
			undismiss := o.dismissed && o.fingerprint != it.Fingerprint
			if _, err := tx.ExecContext(ctx, `UPDATE attention_items SET severity = ?, title = ?, detail = ?, hint = ?,
				repo_id = ?, user_id = ?, fingerprint = ?, last_seen = ?, dismissed = CASE WHEN ? THEN 0 ELSE dismissed END WHERE id = ?`,
				it.Severity, it.Title, it.Detail, it.Hint, nullInt(it.RepoID), nullInt(it.UserID), it.Fingerprint, now, undismiss, o.id); err != nil {
				return nil, err
			}
			if undismiss {
				fresh = append(fresh, it)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attention_items (rule, subject, repo_id, severity, title, detail, hint,
			fingerprint, first_seen, last_seen, user_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			it.Rule, it.Subject, nullInt(it.RepoID), it.Severity, it.Title, it.Detail, it.Hint, it.Fingerprint, now, now, nullInt(it.UserID)); err != nil {
			return nil, err
		}
		fresh = append(fresh, it)
	}
	for k, o := range existing {
		if !seen[k] {
			if _, err := tx.ExecContext(ctx, `UPDATE attention_items SET resolved_at = ? WHERE id = ?`, now, o.id); err != nil {
				return nil, err
			}
		}
	}
	_, _ = tx.ExecContext(ctx, `DELETE FROM attention_items WHERE resolved_at < ?`, now-30*24*3600)
	return fresh, tx.Commit()
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// runRules evaluates and stores attention items, then notifies.
func (s *Server) runRules(ctx context.Context) {
	done := s.jobs.start("rules")
	items, err := s.evaluate(ctx)
	if err != nil {
		done(err, time.Time{})
		if ctx.Err() == nil {
			s.Log.Error("rules", "err", err)
		}
		return
	}
	fresh, err := s.syncAttention(ctx, items)
	done(err, time.Now().Add(5*time.Minute))
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Error("attention", "err", err)
		}
		return
	}
	if len(fresh) > 0 {
		s.Hub.NotifyUI()
		// They won't be fresh again: tell people even if the server is stopping.
		s.notify(context.WithoutCancel(ctx), fresh)
	}
}

// ownAttention: items about the user's own copies and devices, and those
// about a repo they can see (its remotes, its CI).
var ownAttention = `a.user_id = ? OR (a.user_id IS NULL AND a.subject LIKE 'repo:%' AND ` + repoVisibleSQL("a.repo_id") + `)`

func (s *Server) openAttentionCount(ctx context.Context) int {
	var n int
	own, args := scope(ctx, ownAttention)
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM attention_items a
		WHERE a.resolved_at IS NULL AND a.dismissed = 0 AND a.severity != 'info'`+own, args...).Scan(&n)
	return n
}

// --- page ---

type AttentionRow struct {
	ID                    int64
	Rule, Severity, Title string
	Detail, Hint          string
	RepoID                int64
	RepoSlug              string
	FirstSeen             int64
	Dismissed             bool
	Owner                 string // whose it is, when not the viewer's
	CanDismiss            bool
}

func (s *Server) attentionPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	showAll := r.URL.Query().Get("all") == "1"
	q := `SELECT a.id, a.rule, a.severity, a.title, a.detail, a.hint, COALESCE(a.repo_id, 0), COALESCE(r.slug, ''), a.first_seen, a.dismissed,
			COALESCE(a.user_id, 0), COALESCE(u.username, '')
		FROM attention_items a LEFT JOIN repos r ON r.id = a.repo_id LEFT JOIN users u ON u.id = a.user_id WHERE a.resolved_at IS NULL`
	own, args := scope(ctx, ownAttention)
	q += own
	if !showAll {
		q += ` AND a.dismissed = 0`
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY CASE a.severity WHEN 'alert' THEN 0 WHEN 'warn' THEN 1 ELSE 2 END, a.first_seen`, args...)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer rows.Close()
	me := viewer(ctx)
	var all []AttentionRow
	for rows.Next() {
		var a AttentionRow
		var dis int
		var uid int64
		if err := rows.Scan(&a.ID, &a.Rule, &a.Severity, &a.Title, &a.Detail, &a.Hint, &a.RepoID, &a.RepoSlug, &a.FirstSeen, &dis, &uid, &a.Owner); err != nil {
			s.fail(w, err)
			return
		}
		a.Dismissed = dis == 1
		a.CanDismiss = me.Can(PermEveryone) || uid == me.ID
		if uid == me.ID {
			a.Owner = ""
		}
		all = append(all, a)
	}
	rows.Close()
	groups := map[string][]AttentionRow{}
	for _, a := range all {
		a.CanDismiss = a.CanDismiss || a.Owner == "" && s.canManageRepo(ctx, a.RepoID)
		groups[a.Severity] = append(groups[a.Severity], a)
	}
	s.render(w, r, "attention", "Attention", map[string]any{
		"Alert": groups["alert"], "Warn": groups["warn"], "Info": groups["info"], "All": showAll,
	})
}

func (s *Server) dismissAttention(w http.ResponseWriter, r *http.Request) {
	undo := r.FormValue("undo") == "1"
	// Dismissing hides an item for everyone who sees it, so members dismiss
	// their own, and those of repos nobody else shares.
	var uid, repoID int64
	err := s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(user_id, 0), COALESCE(repo_id, 0) FROM attention_items WHERE id = ?`,
		r.PathValue("id")).Scan(&uid, &repoID)
	if me := viewer(r.Context()); err != nil || !me.Can(PermEveryone) && uid != me.ID && (uid != 0 || !s.canManageRepo(r.Context(), repoID)) {
		http.NotFound(w, r)
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE attention_items SET dismissed = ? WHERE id = ?`, boolInt(!undo), r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	s.Hub.NotifyUI()
	redirectBack(w, r, "/attention")
}
