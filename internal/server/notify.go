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

var sevRank = map[string]int{"info": 0, "warn": 1, "alert": 2}

// notify pushes newly opened attention items to ntfy (if configured). It runs
// in the background and never blocks rule evaluation.
func (s *Server) notify(ctx context.Context, items []Item) {
	url := s.setting(ctx, "ntfy_url")
	if url == "" || s.Offline {
		return
	}
	min := sevRank[s.setting(ctx, "notify_min")]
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
	go func() {
		var jobErr error
		defer func() { done(jobErr, time.Time{}) }()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Title", title)
		req.Header.Set("Priority", prio)
		req.Header.Set("Tags", "git")
		if click != "" {
			req.Header.Set("Click", strings.TrimSuffix(click, "/")+"/attention")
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
	}()
}
