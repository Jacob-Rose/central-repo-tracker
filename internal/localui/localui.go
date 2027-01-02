// Package localui is `stray ui`: a web page served by the agent on localhost
// showing this machine's checkouts, what's uncommitted, and whether each
// branch is pushed to every remote. It works without the server and shows
// full detail (file names), since nothing leaves the machine.
package localui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
	"github.com/Jacob-Rose/central-repo-tracker/internal/version"
)

//go:embed page.html app.css app.js icon.svg
var assets embed.FS

var page = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"age":   age,
	"short": func(s string) string { return s[:min(len(s), 8)] },
	"time":  func(t int64) string { return time.Unix(t, 0).Format("2006-01-02 15:04") },
	"join":  strings.Join,
}).ParseFS(assets, "page.html"))

type Server struct {
	St    *agent.Store
	Coll  *agent.Collector
	Token string

	mu     sync.Mutex
	cache  *view
	cached time.Time
}

func New(st *agent.Store) (*Server, error) {
	c, err := agent.NewCollector(st)
	if err != nil {
		return nil, err
	}
	c.LocalView = true
	c.HidePaths = false
	c.Privacy.HashKey = nil // show real file names locally
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return &Server{St: st, Coll: c, Token: hex.EncodeToString(b)}, nil
}

// --- view model ---

type view struct {
	Host      string
	Version   string
	Server    string // enrolled server URL, if any
	Queue     int
	ScannedAt time.Time
	Took      time.Duration
	Items     []*item
	Counts    map[string]int
	Offline   []string
	Missing   []string
	Errors    []string
}

type item struct {
	Key, Name, Path, RealPath string
	Kind                      proto.CheckoutKind
	Snap                      *proto.Snapshot
	Remotes                   []proto.RemoteStatus
	FetchedAt                 int64
	LocalOnly                 []string
	Base                      *proto.BranchBase    // of the current branch; nil if unknown
	OnRemotes                 []proto.BranchRemote // that have the current branch
	Problems                  []badge              // what needs doing, worst first
	Severity                  int                  // 0 clean … 3 alert
	Children                  []*item
}

type badge struct{ Class, Text, Title string }

func (s *Server) load(ctx context.Context, fresh bool) (*view, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !fresh && s.cache != nil && time.Since(s.cached) < 5*time.Second {
		return s.cache, nil
	}
	start := time.Now()
	rep, err := agent.FullScan(ctx, s.St, s.Coll, false)
	if err != nil {
		return nil, err
	}
	v := &view{Version: version.Version, Server: s.St.Get("server_url"), Queue: s.St.QueueDepth(),
		ScannedAt: time.Now(), Took: time.Since(start).Round(time.Millisecond), Counts: map[string]int{}}
	v.Host, _ = os.Hostname()
	for _, r := range rep.Discovery.Offline {
		v.Offline = append(v.Offline, r.Path)
	}
	for _, r := range rep.Discovery.Gone {
		v.Missing = append(v.Missing, r.Path)
	}
	for _, e := range rep.Errors {
		v.Errors = append(v.Errors, e.Error())
	}
	paths := map[string]string{}
	for _, f := range rep.Found {
		if row, err := s.St.CheckoutFor(agent.Locator(f.Path, f.Root), f.Path); err == nil {
			paths[row.Key] = f.Path
		}
	}
	refs := map[string]*proto.RepoRefs{}
	for _, r := range rep.Results {
		if r.Refs != nil {
			refs[r.Key] = r.Refs
		}
	}
	byKey := map[string]*item{}
	var all []*item
	for _, r := range rep.Results {
		if r.Snapshot == nil {
			continue
		}
		it := &item{Key: r.Key, Name: r.Snapshot.Name, Path: r.Snapshot.DisplayPath, RealPath: paths[r.Key],
			Kind: r.Snapshot.Kind, Snap: r.Snapshot}
		rr := refs[r.Key]
		if rr == nil && r.Snapshot.ParentKey != "" {
			rr = refs[r.Snapshot.ParentKey] // worktrees share their repo's refs
		}
		if rr != nil {
			it.Remotes = proto.RemoteStatuses(r.Snapshot.Head, rr.Branches, rr.Remotes)
			it.FetchedAt = rr.FetchedAt
			for _, b := range rr.Branches {
				if b.Name == r.Snapshot.Head.Branch {
					it.Base, it.OnRemotes = b.Base, b.OnRemotes
				}
			}
			if r.Snapshot.Kind == proto.KindMain {
				for _, b := range rr.Branches {
					// The current branch has badges of its own.
					if b.LocalOnly() && (b.Name != r.Snapshot.Head.Branch || len(rr.Remotes) == 0) {
						it.LocalOnly = append(it.LocalOnly, b.Name)
					}
				}
			}
		}
		it.evaluate()
		byKey[r.Key] = it
		all = append(all, it)
	}
	for _, it := range all {
		if p := byKey[it.Snap.ParentKey]; p != nil && it.Kind == proto.KindLinkedWorktree {
			p.Children = append(p.Children, it)
			continue
		}
		v.Items = append(v.Items, it)
	}
	for _, it := range all {
		switch {
		case it.Severity >= 2:
			v.Counts["attention"]++
		default:
			v.Counts["ok"]++
		}
	}
	sort.SliceStable(v.Items, func(i, j int) bool {
		a, b := v.Items[i].worst(), v.Items[j].worst()
		if a != b {
			return a > b
		}
		return strings.ToLower(v.Items[i].Name) < strings.ToLower(v.Items[j].Name)
	})
	s.cache, s.cached = v, time.Now()
	return v, nil
}

func (it *item) worst() int {
	w := it.Severity
	for _, c := range it.Children {
		w = max(w, c.worst())
	}
	return w
}

func (it *item) add(sev int, class, text, title string) {
	it.Problems = append(it.Problems, badge{class, text, title})
	it.Severity = max(it.Severity, sev)
}

func (it *item) evaluate() {
	s := it.Snap
	if s.Error != "" {
		it.add(2, "alert", "error", s.Error)
	}
	if s.Worktree != nil && s.Worktree.Missing {
		it.add(3, "alert", "worktree folder missing", "registered with git but the directory is gone")
	}
	if s.Op != "" {
		it.add(3, "alert", s.Op+" in progress", "")
	}
	if c := s.Counts; c.Conflicted > 0 {
		it.add(3, "alert", fmt.Sprintf("%d conflicted", c.Conflicted), s.ConflictedText())
	}
	if c := s.Counts; c.Staged+c.Unstaged+c.Untracked+c.Redacted > 0 {
		var p []string
		if c.Staged > 0 {
			p = append(p, fmt.Sprintf("%d staged", c.Staged))
		}
		if c.Unstaged > 0 {
			p = append(p, fmt.Sprintf("%d modified", c.Unstaged))
		}
		if c.Untracked > 0 {
			p = append(p, fmt.Sprintf("%d untracked", c.Untracked))
		}
		if c.Redacted > 0 {
			p = append(p, fmt.Sprintf("%d sensitive", c.Redacted))
		}
		title := ""
		if s.DirtySince > 0 {
			title = "uncommitted since " + time.Unix(s.DirtySince, 0).Format("2006-01-02 15:04")
		}
		if files := s.DirtyText(); files != "" {
			if title != "" {
				title += "\n"
			}
			title += files
		}
		it.add(2, "warn", "● "+strings.Join(p, ", "), title)
	}
	pushed, ahead := proto.PushedWithoutUpstream(s, it.Base, it.OnRemotes)
	if u := s.Upstream; u != nil {
		pushed = u.Remote
		switch {
		case u.Gone:
			it.add(2, "warn", "upstream gone", u.GoneText(it.Base))
		case u.Ahead > 0:
			it.add(2, "warn", fmt.Sprintf("↑%d unpushed", u.Ahead), "to "+u.Ref)
		}
		if u.Behind > 0 {
			it.add(1, "info", fmt.Sprintf("↓%d to pull", u.Behind), "from "+u.Ref+" (as of the last fetch)")
		}
	} else if ahead > 0 {
		it.add(2, "warn", fmt.Sprintf("↑%d unpushed", ahead), "to "+pushed)
	} else if proto.NeverPushed(s, len(it.Remotes) > 0, it.Base, it.OnRemotes) {
		it.add(2, "warn", "branch never pushed", "branch "+s.Head.Branch+" is on no remote")
	}
	for _, r := range it.Remotes {
		if pushed == r.Name {
			continue
		}
		if r.Lags(s, it.Base, it.OnRemotes) {
			it.add(1, "info", r.Head+" "+r.Name, "current branch vs "+r.Name)
		}
	}
	if s.Stash != nil {
		it.add(1, "info", fmt.Sprintf("≡ %d stash", s.Stash.Count), "")
	}
	if len(it.LocalOnly) > 0 {
		it.add(1, "info", fmt.Sprintf("%d branch%s on no remote", len(it.LocalOnly), plural(len(it.LocalOnly))), strings.Join(it.LocalOnly, ", "))
	}
	if len(it.Problems) == 0 {
		it.Problems = append(it.Problems, badge{"clean", "✓ clean", ""})
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

func age(unix int64) string {
	if unix == 0 {
		return "never"
	}
	d := time.Since(time.Unix(unix, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// --- HTTP ---

func (s *Server) Handler(addr string) http.Handler {
	mux := http.NewServeMux()
	for name, ct := range map[string]string{"app.css": "text/css", "app.js": "text/javascript", "icon.svg": "image/svg+xml"} {
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ct)
			b, _ := assets.ReadFile(name)
			w.Write(b)
		})
	}
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /open", s.open)
	return s.guard(addr, mux)
}

// guard: only this machine, only someone holding the token (from the URL rt
// opened; kept in a cookie), and only with a matching Host header so other
// websites can't reach it through DNS rebinding.
func (s *Server) guard(addr string, next http.Handler) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	okHost := map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true, "[::1]:" + port: true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !okHost[r.Host] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if t := r.URL.Query().Get("t"); t != "" && subtle.ConstantTimeCompare([]byte(t), []byte(s.Token)) == 1 {
			http.SetCookie(w, &http.Cookie{Name: "rt_ui", Value: s.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie("rt_ui")
		if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.Token)) != 1 {
			http.Error(w, "open the link stray ui printed (it carries an access token)", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Origin") != "" && !okHost[strings.TrimPrefix(strings.TrimPrefix(r.Header.Get("Origin"), "http://"), "https://")] {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	v, err := s.load(r.Context(), r.URL.Query().Get("rescan") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	filter := r.URL.Query().Get("show")
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	var items []*item
	for _, it := range v.Items {
		if filter == "attention" && it.worst() < 2 {
			continue
		}
		if q != "" && !matches(it, q) {
			continue
		}
		items = append(items, it)
	}
	var buf bytes.Buffer
	err = page.Execute(&buf, map[string]any{"V": v, "Items": items, "Show": filter, "Q": r.URL.Query().Get("q")})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

func matches(it *item, q string) bool {
	if strings.Contains(strings.ToLower(it.Name+" "+it.Path+" "+it.Snap.Head.Branch), q) {
		return true
	}
	for _, r := range it.Remotes {
		if strings.Contains(strings.ToLower(r.Name+" "+r.URL), q) {
			return true
		}
	}
	for _, c := range it.Children {
		if matches(c, q) {
			return true
		}
	}
	return false
}

// open reveals a tracked checkout in the file manager. Only paths of
// checkouts from the last scan are accepted.
func (s *Server) open(w http.ResponseWriter, r *http.Request) {
	key := r.FormValue("key")
	s.mu.Lock()
	var path string
	if s.cache != nil {
		var find func([]*item)
		find = func(items []*item) {
			for _, it := range items {
				if it.Key == key {
					path = it.RealPath
				}
				find(it.Children)
			}
		}
		find(s.cache.Items)
	}
	s.mu.Unlock()
	if path == "" {
		http.Error(w, "unknown checkout", http.StatusNotFound)
		return
	}
	_ = Open(path)
	w.WriteHeader(http.StatusNoContent)
}

// Open hands a path or URL to the desktop (file manager / browser).
func Open(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	return cmd.Start()
}
