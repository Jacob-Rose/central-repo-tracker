package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"
)

// notifyGrace is how long a notification may still take once the server is
// stopping. Its items are already stored as seen, so it is never sent again.
const notifyGrace = 2 * time.Second

var sevRank = map[string]int{"info": 0, "warn": 1, "alert": 2}

// notify pushes newly opened attention items to each user who set up ntfy:
// those about their own copies and devices, and those about a repo in their
// space. Admins can ask for everyone's. It runs in the background and never
// blocks rule evaluation.
func (s *Server) notify(ctx context.Context, items []Item) {
	if s.Offline {
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+userCols+`, n.v FROM users u
		JOIN user_settings n ON n.user_id = u.id AND n.k = 'ntfy_url' AND n.v != '' WHERE u.disabled_at IS NULL`)
	if err != nil {
		s.Log.Error("notify", "err", err)
		return
	}
	urls := map[*User]string{}
	for rows.Next() {
		var url string
		if u, err := scanUser(rows, &url); err == nil {
			urls[u] = url
		}
	}
	rows.Close()
	for u, url := range urls {
		all := u.Can(PermEveryone) && s.userSetting(ctx, u.ID, "notify_all") == "1"
		var mine []Item
		for _, it := range items {
			if all || it.UserID == u.ID || it.UserID == 0 && s.repoVisibleTo(ctx, u.ID, it.RepoID) {
				mine = append(mine, it)
			}
		}
		s.push(ctx, url, s.userSetting(ctx, u.ID, "notify_min"), "/attention", mine)
	}
}

// push sends the items of at least severity minSev to an ntfy topic, with a
// link to page.
func (s *Server) push(ctx context.Context, url, minSev, page string, items []Item) {
	min := sevRank[minSev]
	var send []Item
	for _, it := range items {
		if sevRank[it.Severity] >= min {
			send = append(send, it)
		}
	}
	if len(send) == 0 {
		return
	}
	title, body, prio := "", "", "default"
	top := 0
	for _, it := range send {
		top = max(top, sevRank[it.Severity])
	}
	if top == 2 {
		prio = "high"
	}
	if len(send) == 1 {
		title = send[0].Title
		body = strings.TrimSpace(send[0].Detail + "\n" + send[0].Hint)
	} else {
		title = fmt.Sprintf("%d new things need attention", len(send))
		var b strings.Builder
		for i, it := range send {
			if i == 8 {
				fmt.Fprintf(&b, "…and %d more", len(send)-i)
				break
			}
			fmt.Fprintf(&b, "• %s\n", it.Title)
		}
		body = b.String()
	}
	if body == "" {
		body = title
	}
	click := s.setting(ctx, "public_url")
	done := s.jobs.start("attention_notify")
	s.life.run(ctx, "notification", notifyGrace, func(ctx context.Context) {
		var jobErr error
		defer func() { done(jobErr, time.Time{}) }()
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Title", title)
		req.Header.Set("Priority", prio)
		req.Header.Set("Tags", "git")
		if click != "" {
			req.Header.Set("Click", strings.TrimSuffix(click, "/")+page)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			// The topic URL is a secret: keep it out of logs and status.
			var ue *neturl.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			jobErr = err
			s.Log.Warn("ntfy", "err", err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			jobErr = fmt.Errorf("ntfy: HTTP %d", resp.StatusCode)
			s.Log.Warn("ntfy", "status", resp.StatusCode)
		}
	})
}
