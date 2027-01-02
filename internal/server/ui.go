package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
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
	"ago":   ago,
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
	"asset": asset,
	// Commit graph: whether a checkout is being worked on, and as text.
	"clock":     func(u int64) string { return time.Unix(u, 0).Format("15:04") },
	"working":   working,
	"activity":  activity,
	"activeFor": func() int { return activeFor },
	"minutes":   func(s int) int { return s / 60 },
}

// asset is a static file's address. It changes with the file, so a new
// version's pages never run with the last one's cached script or styles.
func asset(name string) (string, error) {
	b, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return fmt.Sprintf("/static/%s?v=%x", name, sum[:6]), nil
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
	User   *User  // who is looking (nil: signed out)
	Here   string // this page's URL
	Alerts int    // open attention items
	Review int    // pull requests waiting for this user's review
	Asked  int    // repo requests waiting for this user's answer
	Token  bool   // through a read-only API token
	Data   any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	t := s.pages.t[name]
	if t == nil {
		http.Error(w, "no template "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	u := viewer(r.Context())
	if u == nil {
		u = s.sessionUser(r) // the login page
	}
	pd := pageData{Title: title, Nav: name, Authed: u != nil, User: u, Token: isReadToken(r), Data: data, Here: hereURL(r), Flash: r.URL.Query().Get("flash")}
	if u.Can(PermRepos) {
		pd.Asked = s.openRequests(r.Context())
	}
	if viewer(r.Context()) != nil {
		pd.Review = s.waitingReviews(r.Context())
		pd.Alerts = s.openAttentionCount(r.Context())
	}
	if err := t.Execute(&buf, pd); err != nil {
		s.Log.Error("render", "page", name, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}

// hereURL is the page's address without its one-time message.
func hereURL(r *http.Request) string {
	q := r.URL.Query()
	q.Del("flash")
	u := url.URL{Path: r.URL.Path, RawQuery: q.Encode()}
	return u.String()
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.Log.Error("ui", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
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
	// Ends when the browser leaves or the server stops; the browser then
	// reconnects after retry.
	ctx, cancel := s.life.bind(r.Context(), 0)
	defer cancel()
	ch, unsubscribe := s.Hub.SubscribeUI()
	defer unsubscribe()
	fmt.Fprint(w, "retry: 5000\n\n")
	fl.Flush()
	keep := time.NewTicker(25 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-ctx.Done():
			return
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
	Devices []Device
	Repos   []*Repo
	Counts  map[string]int
	Filter  string
	Query   string
	Sort    string
	Sorts   []RepoSort
}

// sortCookie remembers the dashboard's order per browser.
const sortCookie = "stray_sort"

// dashSort is the order asked for (?sort=), else the one remembered, else
// the default. Asking for one remembers it, and each visit renews that. A live
// refresh only repeats its tab's address, so it must not undo a newer choice
// made in another tab.
func dashSort(w http.ResponseWriter, r *http.Request) string {
	key := r.URL.Query().Get("sort")
	if !validSort(key) {
		c, err := r.Cookie(sortCookie)
		if err != nil || !validSort(c.Value) {
			return repoSorts[0].Key
		}
		key = c.Value
	}
	if r.Header.Get("X-Live") == "" {
		http.SetCookie(w, &http.Cookie{Name: sortCookie, Value: key, Path: "/", MaxAge: 365 * 24 * 3600,
			HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	return key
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
		if len(rp.Pulls)+rp.MorePulls > 0 {
			counts["pulls"]++
		}
		if rp.Issues > 0 {
			counts["issues"]++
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
		case "pulls":
			if len(rp.Pulls)+rp.MorePulls == 0 {
				continue
			}
		case "issues":
			if rp.Issues == 0 {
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
		Sort: sort, Sorts: repoSorts})
}

// --- repo detail ---

type repoData struct {
	Repo      *Repo
	Checkouts []*Checkout
	History   *History
	CI        []CIStatus
	Remotes   []*RemoteSummary
	Sync      *RemoteSync
	Graph     *Graph
	Agents    []GraphAgent
	GraphRows int  // rows loaded
	GraphMore int  // rows to ask for to load older history (0: none)
	Squash    bool // the graph is squashed
	People    *People
	Share     *repoShare // nil: nobody to share with, or no copies
	CanManage bool       // may rename and archive it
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
	hist, err := s.repoHistory(ctx, id, historyBefore(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	issues, err := s.loadIssues(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, i := range issues {
		if i.RepoID == id {
			repo.Issues++
			repo.MyIssues += boolInt(i.ForMe)
		}
	}
	ci, _ := s.repoCI(ctx, id)
	var sync *RemoteSync
	if ix, err := loadRemoteIndex(ctx, s.DB); err == nil {
		sync = s.remoteSync(ctx, ix, id, cos)
	}
	d := repoData{Repo: repo, History: hist, CI: ci, Remotes: buildRemoteSummaries(cos), Sync: sync}
	s.fillGraph(r, &d, id, cos)
	d.Checkouts = nest(cos)
	d.CanManage = s.canManageRepo(ctx, id)
	if !viewer(ctx).Personal {
		if d.People, err = s.repoPeople(ctx, id, r.URL.Query().Get("people")); err != nil {
			s.fail(w, err)
			return
		}
	}
	if viewer(ctx).Team {
		shares, err := s.repoShares(ctx, id)
		if err != nil {
			s.fail(w, err)
			return
		}
		if len(shares) > 0 {
			d.Share = &shares[0]
		}
	}
	s.render(w, r, "repo", repo.Name, d)
}

// fillGraph adds the commit graph and the agents at work to a repo page.
// The graph_rows parameter is how many rows the page has loaded (the graph
// grows as it's scrolled to its oldest end); the graphSquash cookie, set by
// the page's Squashed button, folds runs of commits. A read-only token gets what's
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
	if all, err := s.withShared(r.Context(), id, live); err == nil {
		live = all
	} else {
		s.Log.Warn("shared copies", "repo", id, "err", err)
	}
	ck, err := r.Cookie("graphSquash")
	squash, step := err == nil && ck.Value == "1", graphRowsStep
	if squash {
		step = graphSquashStep
	}
	graph, err := s.repoGraph(r.Context(), id, live, rows, !isReadToken(r), squash)
	if err != nil {
		s.Log.Warn("repo graph", "repo", id, "err", err)
	}
	d.Graph, d.Agents, d.GraphRows, d.Squash = graph, repoAgents(live), rows, squash
	if graph != nil && graph.More && rows < graphRowsMax {
		d.GraphMore = min(rows+step, graphRowsMax)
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

// createEnrollCode makes a single-use code whose device will belong to uid.
func (s *Server) createEnrollCode(ctx context.Context, uid int64) (code string, exp time.Time, err error) {
	code = enrollCode()
	exp = time.Now().Add(15 * time.Minute)
	if _, err = s.DB.ExecContext(ctx, `INSERT INTO enroll_codes (code_hash, expires_at, user_id) VALUES (?, ?, ?)`,
		hashToken(normalizeCode(code)), exp.Unix(), uid); err != nil {
		return "", exp, err
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM enroll_codes WHERE expires_at < ?`, time.Now().Add(-24*time.Hour).Unix())
	return code, exp, nil
}

func (s *Server) newEnrollCode(w http.ResponseWriter, r *http.Request) {
	code, exp, err := s.createEnrollCode(r.Context(), viewer(r.Context()).ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/devices?code="+code+"&exp="+exp.Format("15:04"), http.StatusSeeOther)
}

// updateDevice changes one of the viewer's devices (any, for an admin). It
// answers the request and returns false when there is no such device.
func (s *Server) updateDevice(w http.ResponseWriter, r *http.Request, set string, args ...any) bool {
	own, ownArgs := scope(r.Context(), `user_id = ?`)
	args = append(append(args, r.PathValue("id")), ownArgs...)
	res, err := s.DB.ExecContext(r.Context(), `UPDATE devices SET `+set+` WHERE id = ?`+own, args...)
	if err != nil {
		s.fail(w, err)
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		http.NotFound(w, r)
		return false
	}
	return true
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	if !s.updateDevice(w, r, `revoked_at = ?`, time.Now().Unix()) {
		return
	}
	me := viewer(r.Context())
	var owner int64
	var name string
	_ = s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(user_id, 0), name FROM devices WHERE id = ?`, r.PathValue("id")).Scan(&owner, &name)
	if owner != me.ID {
		s.audit(r, me.ID, "device.revoke", name, "")
	}
	s.Changed()
	redirectBack(w, r, "/devices")
}

func (s *Server) renameDevice(w http.ResponseWriter, r *http.Request) {
	if name := strings.TrimSpace(r.FormValue("name")); name != "" {
		if !s.updateDevice(w, r, `name = ?`, name) {
			return
		}
		s.Changed()
	}
	http.Redirect(w, r, "/devices", http.StatusSeeOther)
}

// setDevicePrivate keeps a device out of what other members see (private=1).
func (s *Server) setDevicePrivate(w http.ResponseWriter, r *http.Request) {
	if !s.updateDevice(w, r, `private = ?`, boolInt(r.FormValue("private") == "1")) {
		return
	}
	s.Changed()
	http.Redirect(w, r, "/devices", http.StatusSeeOther)
}

func (s *Server) rescanDevice(w http.ResponseWriter, r *http.Request) {
	if !s.updateDevice(w, r, `id = id`) { // only checks whose it is
		return
	}
	s.Hub.Hint(r.PathValue("id"), hintAll())
	http.Redirect(w, r, "/devices?flash=Rescan+requested", http.StatusSeeOther)
}
