package server

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type settingField struct {
	Key, Label, Help, Value, Type string
}

var settingOrder = []struct{ key, label, help, typ string }{
	{"dirty_warn_days", "Uncommitted work: warn after (days)", "", "number"},
	{"dirty_alert_days", "Uncommitted work: alert after (days)", "", "number"},
	{"worktree_idle_hours", "Worktree with work counts as abandoned after (hours)", "Agent worktrees become alerts; others warnings.", "number"},
	{"stash_days", "Mention stashes older than (days)", "", "number"},
	{"device_stale_days", "Device with unfinished work is stale after (days)", "", "number"},
	{"worktree_sprawl", "Flag this many worktrees of one repo on one device", "", "number"},
	{"forge_poll_minutes", "Poll forges every (minutes)", "Webhooks make this nearly irrelevant.", "number"},
	{"remote_sync_hours", "Remotes may disagree for (hours)", "Before a repo whose remotes hold different commits (GitHub vs a Gitea copy) is flagged. Pull mirrors also get their own sync interval.", "number"},
	{"ntfy_url", "ntfy topic URL for push notifications", "e.g. https://ntfy.sh/my-secret-topic or your own ntfy server. Empty = off.", "url"},
	{"public_url", "Public URL of this server", "Used for links in notifications, e.g. https://repos.example.lan", "url"},
	{"notify_min", "Notify for", "alert = only the important things; warn = also warnings.", "text"},
	{"webhook_secret", "Webhook secret", "Shared secret for GitHub/Gitea webhooks to /hooks/github and /hooks/gitea.", "text"},
	{"ci_token", "CI token", "Bearer token the repo-tracker GitHub/Gitea action uses to post CI status.", "text"},
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) { s.renderSettings(w, r, "") }

// renderSettings shows the settings page; newToken is a just-created read
// token to show once. A read token sees secrets masked, and no tokens.
func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, newToken string) {
	ctx := r.Context()
	readOnly := isReadToken(r)
	var fields []settingField
	for _, f := range settingOrder {
		v := s.setting(ctx, f.key)
		if readOnly && secretSettings[f.key] {
			v = maskSecret(v)
		}
		fields = append(fields, settingField{Key: f.key, Label: f.label, Help: f.help, Type: f.typ, Value: v})
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	data := map[string]any{"Fields": fields, "Server": scheme + "://" + r.Host, "ReadOnly": readOnly}
	if !readOnly {
		toks, err := s.apiTokens(ctx)
		if err != nil {
			s.fail(w, err)
			return
		}
		data["Tokens"] = toks
		data["NewToken"] = newToken
	}
	s.render(w, r, "settings", "Settings", data)
}

// maskSecret is how a secret setting is shown to a read token.
func maskSecret(v string) string {
	if v == "" {
		return "not set"
	}
	return "set"
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.fail(w, err)
		return
	}
	keys := make([]string, 0, len(settingDefaults))
	for k := range settingDefaults {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := r.PostForm[k]; !ok {
			continue
		}
		v := strings.TrimSpace(r.PostFormValue(k))
		if def := settingDefaults[k]; def != "" {
			if _, err := strconv.Atoi(def); err == nil {
				if n, err := strconv.Atoi(v); err != nil || n < 1 {
					continue // keep numeric settings numeric and positive
				}
			}
		}
		if k == "notify_min" && v != "alert" && v != "warn" && v != "info" {
			continue
		}
		if (k == "ntfy_url" || k == "public_url") && v != "" {
			if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
				continue
			}
		}
		if err := setSetting(ctx, s.DB, k, v); err != nil {
			s.fail(w, err)
			return
		}
	}
	if g := r.PostFormValue("gen"); g == "webhook_secret" || g == "ci_token" {
		_ = setSetting(ctx, s.DB, g, randomToken(24))
	}
	s.Changed()
	http.Redirect(w, r, "/settings?flash=Saved", http.StatusSeeOther)
}

func redirectBack(w http.ResponseWriter, r *http.Request, fallback string) {
	to := fallback
	if ref := r.Header.Get("Referer"); ref != "" {
		if u, err := url.Parse(ref); err == nil && (u.Host == "" || u.Host == r.Host) {
			to = u.RequestURI()
		}
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}
