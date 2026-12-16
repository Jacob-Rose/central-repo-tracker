package server

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed templates/*.html
var templatesFS embed.FS

type pages struct {
	t map[string]*template.Template
}

var funcs = template.FuncMap{
	"age":   Age,
	"short": shortOID,
	"time": func(u int64) string {
		if u == 0 {
			return "—"
		}
		return time.Unix(u, 0).Format("2006-01-02 15:04")
	},
	"join":  strings.Join,
	"list":  func(v ...any) []any { return v },
	"lower": strings.ToLower,
	// Commit graph: whether a checkout is being worked on, and as text.
	"working":   working,
	"activity":  activity,
	"activeFor": func() int { return activeFor },
	"minutes":   func(s int) int { return s / 60 },
}

func mustParsePages() *pages {
	p := &pages{t: map[string]*template.Template{}}
	entries, err := templatesFS.ReadDir("templates")
	if err != nil {
		panic(err)
	}
	for _, e := range entries {
		name := e.Name()
		if name == "layout.html" || name == "partials.html" {
			continue
		}
		t := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(templatesFS,
			"templates/layout.html", "templates/partials.html", "templates/"+name))
		p.t[strings.TrimSuffix(name, ".html")] = t
	}
	return p
}

type pageData struct {
	Title  string
	Nav    string
	Flash  string
	Authed bool
	Data   any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	t := s.pages.t[name]
	if t == nil {
		http.Error(w, "no template "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	pd := pageData{Title: title, Nav: name, Authed: isReadToken(r) || s.loggedIn(r), Data: data, Flash: r.URL.Query().Get("flash")}
	if err := t.Execute(&buf, pd); err != nil {
		s.Log.Error("render", "page", name, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.Log.Error("ui", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// --- login ---

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", "Sign in", map[string]string{"Next": r.URL.Query().Get("next"), "Error": r.URL.Query().Get("error")})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	next := r.FormValue("next")
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	if !s.checkPassword(r.FormValue("password")) {
		time.Sleep(500 * time.Millisecond)
		http.Redirect(w, r, "/login?error=1&next="+urlQueryEscape(next), http.StatusSeeOther)
		return
	}
	if err := s.newSession(r.Context(), w, r); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_, _ = s.DB.ExecContext(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- live updates ---

func (s *Server) uiEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, cancel := s.Hub.SubscribeUI()
	defer cancel()
	fmt.Fprint(w, "retry: 5000\n\n")
	fl.Flush()
	keep := time.NewTicker(25 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.stopping:
			return // shutting down; the browser reconnects after retry
		case <-ch:
			fmt.Fprint(w, "data: changed\n\n")
			fl.Flush()
		case <-keep.C:
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		}
	}
}

// --- dashboard ---

type dashData struct {
	Devices   []Device
	Repos     []*Repo
	Counts    map[string]int
	Filter    string
	Query     string
	Sort      string
	Sorts     []RepoSort
	Attention int
}

// sortCookie remembers the dashboard's order per browser.
const sortCookie = "rt_sort"

// dashSort is the order asked for (?sort=), else the one remembered, else
// the default. Asking for one remembers it.
func dashSort(w http.ResponseWriter, r *http.Request) string {
	if q := r.URL.Query().Get("sort"); validSort(q) {
		http.SetCookie(w, &http.Cookie{Name: sortCookie, Value: q, Path: "/", MaxAge: 365 * 24 * 3600,
			HttpOnly: true, SameSite: http.SameSiteLaxMode})
		return q
	}
	if c, err := r.Cookie(sortCookie); err == nil && validSort(c.Value) {
		return c.Value
	}
	return repoSorts[0].Key
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	devs, err := s.loadDevices(ctx, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	repos, err := s.loadRepos(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	filter := r.URL.Query().Get("show")
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	counts := map[string]int{}
	var shown []*Repo
	for _, rp := range repos {
		// Archived repos show only under their own filter, and count only there.
		if rp.Archived() {
			counts["archived"]++
			if filter == "archived" && (q == "" || strings.Contains(strings.ToLower(rp.Name), q)) {
				shown = append(shown, rp)
			}
			continue
		}
		counts["all"]++
		if rp.Severity >= SevWarn {
			counts["attention"]++
		}
		if rp.Count > 0 {
			counts["local"]++
		}
		if rp.Count == 0 {
			counts["remote"]++
		}
		if q != "" && !strings.Contains(strings.ToLower(rp.Name), q) {
			continue
		}
		switch filter {
		case "archived":
			continue
		case "attention":
			if rp.Severity < SevWarn {
				continue
			}
		case "local":
			if rp.Count == 0 {
				continue
			}
		case "remote":
			if rp.Count > 0 {
				continue
			}
		}
		shown = append(shown, rp)
	}
	sort := dashSort(w, r)
	sortRepos(shown, sort)
	s.render(w, r, "dashboard", "Repos", dashData{Devices: devs, Repos: shown, Counts: counts, Filter: filter, Query: q,
		Sort: sort, Sorts: repoSorts, Attention: s.openAttentionCount(ctx)})
}

// --- repo detail ---

type repoData struct {
	Repo      *Repo
	Checkouts []*Checkout
	Events    []Event
	CI        []CIStatus
	Remotes   []*RemoteSummary
	Sync      *RemoteSync
	Graph     *Graph
	Agents    []GraphAgent
	GraphRows int // rows loaded
	GraphMore int // rows to ask for to load older history (0: none)
}

func (s *Server) repoPage(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	repo, err := s.repoByID(ctx, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if repo == nil {
		http.NotFound(w, r)
		return
	}
	cos, err := s.loadCheckouts(ctx, id, r.URL.Query().Get("deleted") == "1")
	if err != nil {
		s.fail(w, err)
		return
	}
	ev, err := s.repoEvents(ctx, id, 50)
	if err != nil {
		s.fail(w, err)
		return
	}
	ci, _ := s.repoCI(ctx, id)
	var sync *RemoteSync
	if ix, err := loadRemoteIndex(ctx, s.DB); err == nil {
		sync = s.remoteSync(ctx, ix, id, cos)
	}
	d := repoData{Repo: repo, Events: ev, CI: ci, Remotes: buildRemoteSummaries(cos), Sync: sync}
	s.fillGraph(r, &d, id, cos)
	d.Checkouts = nest(cos)
	s.render(w, r, "repo", repo.Name, d)
}

// fillGraph adds the commit graph and the agents at work to a repo page.
// The graph_rows parameter is how many rows the page has loaded (the graph
// grows as it's scrolled to its oldest end). A read-only token gets what's
// cached: only a signed-in GET reads more history from a forge.
func (s *Server) fillGraph(r *http.Request, d *repoData, id int64, cos []*Checkout) {
	var live []*Checkout
	for _, c := range cos {
		if c.Status != "deleted" {
			live = append(live, c)
		}
	}
	rows := graphRowsStep
	if n, err := strconv.Atoi(r.URL.Query().Get("graph_rows")); err == nil {
		rows = min(max(n, graphRowsStep), graphRowsMax)
	}
	graph, err := s.repoGraph(r.Context(), id, live, rows, !isReadToken(r))
	if err != nil {
		s.Log.Warn("repo graph", "repo", id, "err", err)
	}
	d.Graph, d.Agents, d.GraphRows = graph, repoAgents(live), rows
	if graph != nil && graph.More && rows < graphRowsMax {
		d.GraphMore = min(rows+graphRowsStep, graphRowsMax)
	}
}

// repoGraphPart is the repo page's commit graph card alone, with graph_rows
// rows: the page swaps it in to load older history.
func (s *Server) repoGraphPart(w http.ResponseWriter, r *http.Request) {
	id, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	repo, err := s.repoByID(r.Context(), id)
	if err != nil || repo == nil {
		http.NotFound(w, r)
		return
	}
	cos, err := s.loadCheckouts(r.Context(), id, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	d := repoData{Repo: repo}
	s.fillGraph(r, &d, id, cos)
	var buf bytes.Buffer
	if err := s.pages.t["repo"].ExecuteTemplate(&buf, "graph-card", d); err != nil {
		s.Log.Error("render", "page", "graph", "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}

// --- devices ---

type devicesData struct {
	Devices []Device
	Code    string
	Expires string
	Server  string
	Via     string // where Server came from ("" = the browser's address)
}

func (s *Server) devicesPage(w http.ResponseWriter, r *http.Request) {
	devs, err := s.loadDevices(r.Context(), true)
	if err != nil {
		s.fail(w, err)
		return
	}
	server, via := s.enrollServerURL(r)
	d := devicesData{Devices: devs, Code: r.URL.Query().Get("code"), Expires: r.URL.Query().Get("exp"), Server: server, Via: via}
	if isReadToken(r) {
		d.Code, d.Expires = "", "" // enroll codes are for the admin only
	}
	s.render(w, r, "devices", "Devices", d)
}

func (s *Server) newEnrollCode(w http.ResponseWriter, r *http.Request) {
	code := enrollCode()
	exp := time.Now().Add(15 * time.Minute)
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO enroll_codes (code_hash, expires_at) VALUES (?, ?)`,
		hashToken(normalizeCode(code)), exp.Unix()); err != nil {
		s.fail(w, err)
		return
	}
	_, _ = s.DB.ExecContext(r.Context(), `DELETE FROM enroll_codes WHERE expires_at < ?`, time.Now().Add(-24*time.Hour).Unix())
	http.Redirect(w, r, "/devices?code="+code+"&exp="+exp.Format("15:04"), http.StatusSeeOther)
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE devices SET revoked_at = ? WHERE id = ?`, time.Now().Unix(), r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	s.Changed()
	http.Redirect(w, r, "/devices?flash=Device+revoked", http.StatusSeeOther)
}

func (s *Server) renameDevice(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name != "" {
		if _, err := s.DB.ExecContext(r.Context(), `UPDATE devices SET name = ? WHERE id = ?`, name, r.PathValue("id")); err != nil {
			s.fail(w, err)
			return
		}
		s.Changed()
	}
	http.Redirect(w, r, "/devices", http.StatusSeeOther)
}

func (s *Server) rescanDevice(w http.ResponseWriter, r *http.Request) {
	s.Hub.Hint(r.PathValue("id"), hintAll())
	http.Redirect(w, r, "/devices?flash=Rescan+requested", http.StatusSeeOther)
}
