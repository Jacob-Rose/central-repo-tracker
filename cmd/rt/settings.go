package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/Jacob-Rose/central-repo-tracker/internal/agent"
	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// stray settings: the settings of stray roots, privacy and config on one screen.
// Changes are kept until saved: turning a folder off takes it off the server,
// which shouldn't happen in passing.
func cmdSettings(ctx context.Context, st *agent.Store, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: stray settings")
	}
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		return fmt.Errorf("rt settings needs a terminal; in scripts use stray config and stray privacy")
	}
	items, err := loadSettings(st)
	if err != nil {
		return err
	}
	m := &settingsUI{items: items, onSave: st.ConfigChanged} // Store.Set alone doesn't tell the daemon
	if err := m.run(ctx, in, out); err != nil {
		return err
	}
	if m.saved > 0 {
		fmt.Printf("Saved %d change%s.\n", m.saved, plural(m.saved, "", "s"))
	}
	return nil
}

// --- what can be set ---

type choice struct{ value, name, help string }

type setting struct {
	section string // starts a new one when it differs from the item before
	label   string
	help    string
	choices []choice // nil: free text
	value   string
	was     string // as saved
	check   func(string) error
	save    func(string) error
}

func (s *setting) changed() bool { return s.value != s.was }

func (s *setting) choice() int {
	for i, c := range s.choices {
		if c.value == s.value {
			return i
		}
	}
	return 0
}

func levelChoices() []choice {
	return []choice{
		{proto.PrivacyOff.String(), "off", "Not reported. What the server already has of it is removed."},
		{proto.PrivacyMeta.String(), "counts only", "Branches and how many files changed, without their names."},
		{proto.PrivacyPaths.String(), "file names", "Also the names of changed files, and the first line of commit messages."},
		{proto.PrivacyStats.String(), "names + line counts", "Also how many lines changed in each file."},
	}
}

const sameAsFolder = "" // an override's value once removed

func loadSettings(st *agent.Store) ([]*setting, error) {
	roots, err := st.Roots()
	if err != nil {
		return nil, err
	}
	overrides, err := st.Overrides()
	if err != nil {
		return nil, err
	}
	var items []*setting
	add := func(s *setting, value string) {
		s.value, s.was = value, value
		items = append(items, s)
	}

	const folders = "What the server gets to see, per folder"
	paths := make([]string, 0, len(overrides))
	for p := range overrides {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	override := func(p, indent string) {
		add(&setting{section: folders, label: indent + tildePath(p),
			help:    "Set for this folder only (stray privacy).",
			choices: append(levelChoices(), choice{sameAsFolder, "no own setting", "Follows the folder it is in."}),
			save: func(v string) error {
				if v == sameAsFolder {
					return st.RemoveOverride(p)
				}
				l, err := proto.ParsePrivacyLevel(v)
				if err != nil {
					return err
				}
				return st.SetOverride(p, l)
			}}, overrides[p].String())
	}
	shown := map[string]bool{}
	for _, r := range roots {
		level := r.Privacy
		// An override of the root itself is what counts (agent.LevelFor).
		ov, own := overrides[r.Path]
		if own {
			level = ov
			shown[r.Path] = true
		}
		add(&setting{section: folders, label: tildePath(r.Path),
			help:    "For one repo inside it: stray privacy <path> off|meta|paths|stats",
			choices: levelChoices(),
			save: func(v string) error {
				l, err := proto.ParsePrivacyLevel(v)
				if err != nil {
					return err
				}
				if own {
					return st.SetOverride(r.Path, l)
				}
				return st.SetRootPrivacy(r.Path, l)
			}}, level.String())
		for _, p := range paths {
			if !shown[p] && within(p, r.Path) {
				shown[p] = true
				override(p, "  ")
			}
		}
	}
	for _, p := range paths { // set before the folder was added, or left from one
		if !shown[p] {
			override(p, "")
		}
	}

	config := func(s *setting, key string) {
		s.save = func(v string) error {
			if v == "" {
				return st.Unset(key)
			}
			return st.Set(key, v)
		}
		add(s, st.Get(key))
	}
	const everywhere = "In all folders"
	config(&setting{section: everywhere, label: "Folder locations", choices: []choice{
		{"", "full path", "The server shows where each copy is, such as ~/code/app."},
		{"1", "name only", "The server shows only the folder's own name."},
	}}, "hide_paths")
	config(&setting{section: everywhere, label: "Never name these files", check: checkPatterns,
		help: "More patterns to only count, separated by commas: *.sqlite, notes/*. Files that look like secrets (.env, *.key, …) never are named."}, "deny_extra")
	config(&setting{section: everywhere, label: "Scramble file names with a key",
		help: "With a key here, the server gets a code for each file instead of its name. Use the same key on all your computers. Empty: names as they are."}, "path_hash_key")
	config(&setting{section: "Stray itself", label: "Install updates", choices: []choice{
		{"", "automatically", "The background service installs new releases."},
		{"off", "only when asked", "Run stray update to install a new release."},
	}}, "auto_update")
	// As the code reading them does, take any other value for the default.
	for _, s := range items {
		if s.choices != nil && s.choices[s.choice()].value != s.value {
			s.value = s.choices[0].value
			s.was = s.value
		}
	}
	return items, nil
}

func checkPatterns(v string) error {
	for _, p := range strings.Split(v, ",") {
		if _, err := path.Match(strings.TrimSpace(p), ""); err != nil {
			return fmt.Errorf("%q isn't a valid pattern", strings.TrimSpace(p))
		}
	}
	return nil
}

func tildePath(p string) string {
	if h, err := os.UserHomeDir(); err == nil && within(p, h) {
		if rel, err := filepath.Rel(h, p); err == nil && rel != "." {
			return filepath.Join("~", rel)
		}
	}
	return p
}

// --- the screen ---

type settingsUI struct {
	items   []*setting
	cur     int
	top     int // first body line shown
	editing bool
	text    []rune // while editing
	asking  bool   // whether to save before leaving
	msg     string
	saved   int
	done    bool
	onSave  func()
}

const (
	keyUp    = "up"
	keyDown  = "down"
	keyLeft  = "left"
	keyRight = "right"
	keyEnter = "enter"
	keyEsc   = "esc"
	keyBack  = "backspace"
	keyCtrlC = "ctrl-c"
	keyCtrlU = "ctrl-u"
)

// key handles one key press: a name above, or the character typed.
func (m *settingsUI) key(k string) {
	m.msg = ""
	s := m.items[m.cur]
	switch {
	case k == keyCtrlC:
		m.done = true // as everywhere else: out, saving nothing
	case m.editing:
		switch k {
		case keyEnter:
			v := strings.TrimSpace(string(m.text))
			if s.check != nil {
				if err := s.check(v); err != nil {
					m.msg = err.Error()
					return
				}
			}
			s.value, m.editing = v, false
		case keyEsc:
			m.editing = false
		case keyBack:
			if n := len(m.text); n > 0 {
				m.text = m.text[:n-1]
			}
		case keyCtrlU:
			m.text = nil
		default:
			if utf8.RuneCountInString(k) == 1 {
				m.text = append(m.text, []rune(k)...)
			}
		}
	case m.asking:
		switch k {
		case "y", "Y", keyEnter:
			m.asking = false
			m.done = m.saveAll()
		case "n", "N":
			m.done = true
		case keyEsc:
			m.asking = false
		}
	default:
		switch k {
		case keyUp, "k":
			m.cur = max(0, m.cur-1)
		case keyDown, "j":
			m.cur = min(len(m.items)-1, m.cur+1)
		case keyLeft, "h":
			if s.choices != nil {
				s.value = s.choices[max(0, s.choice()-1)].value
			}
		case keyRight, "l":
			if s.choices != nil {
				s.value = s.choices[min(len(s.choices)-1, s.choice()+1)].value
			}
		case keyEnter, " ":
			if s.choices != nil {
				s.value = s.choices[(s.choice()+1)%len(s.choices)].value
			} else {
				m.editing, m.text = true, []rune(s.value)
			}
		case "u":
			s.value = s.was
		case "s":
			m.saveAll()
		case "q", keyEsc:
			if m.unsaved() > 0 {
				m.asking = true
			} else {
				m.done = true
			}
		}
	}
}

func (m *settingsUI) unsaved() int {
	n := 0
	for _, s := range m.items {
		if s.changed() {
			n++
		}
	}
	return n
}

// saveAll saves what was changed and reports whether all of it was.
func (m *settingsUI) saveAll() bool {
	n := 0
	for _, s := range m.items {
		if !s.changed() {
			continue
		}
		if err := s.save(s.value); err != nil {
			m.msg = "Couldn't save " + strings.TrimSpace(s.label) + ": " + err.Error()
			m.saved += n
			return false
		}
		s.was = s.value
		n++
	}
	m.saved += n
	if n > 0 {
		if m.onSave != nil {
			m.onSave()
		}
		m.msg = fmt.Sprintf("Saved %d change%s.", n, plural(n, "", "s"))
	}
	return true
}

const (
	sgrBold    = "\x1b[1m"
	sgrDim     = "\x1b[2m"
	sgrReverse = "\x1b[7m"
	sgrReset   = "\x1b[0m"
)

// view draws the screen: at most h lines of at most w columns.
func (m *settingsUI) view(w, h int) []string {
	w = max(w, 20)
	style := func(sgr, s string) string { return sgr + fit(s, w) + sgrReset }

	labels := 0
	for _, s := range m.items {
		labels = max(labels, utf8.RuneCountInString(s.label))
	}
	labels = min(labels, max(10, w-28))

	var body []string
	curLine, section := 0, ""
	for i, s := range m.items {
		if s.section != section {
			if section != "" {
				body = append(body, "")
			}
			section = s.section
			body = append(body, style(sgrBold, section))
		}
		mark, value := " ", s.value
		if s.changed() {
			mark = "*"
		}
		switch {
		case s.choices != nil:
			c := s.choice()
			l, r := "‹", "›"
			if c == 0 {
				l = " "
			}
			if c == len(s.choices)-1 {
				r = " "
			}
			value = l + " " + s.choices[c].name + " " + r
		case m.editing && i == m.cur:
			// The end being typed at stays in view.
			room := max(1, w-labels-7)
			t := m.text
			if len(t) > room {
				t = t[len(t)-room:]
			}
			value = "  " + string(t) + "▏"
		case value == "":
			value = "  (none)"
		default:
			value = "  " + value
		}
		line := fmt.Sprintf(" %s %s  %s", mark, pad(fitPath(s.label, labels), labels), value)
		if i == m.cur {
			curLine = len(body)
			line = style(sgrReverse, pad(line, w))
		} else {
			line = fit(line, w)
		}
		body = append(body, line)
	}

	s := m.items[m.cur]
	help := s.help
	if s.choices != nil {
		help = strings.TrimSpace(s.choices[s.choice()].help + " " + s.help)
	}
	foot := []string{""}
	for _, l := range wrap(help, w) {
		foot = append(foot, fit(l, w))
	}
	foot = append(foot, "")
	if m.msg != "" {
		foot = append(foot, style(sgrBold, m.msg))
	}
	keys := "↑↓ move · ←→ change · s save · u undo · q quit"
	switch n := m.unsaved(); {
	case m.asking:
		keys = fmt.Sprintf("Save %d change%s? y yes · n no · esc go back", n, plural(n, "", "s"))
	case m.editing:
		keys = "enter done · esc cancel · ctrl-u clear"
	case s.choices == nil:
		keys = "↑↓ move · enter edit · s save · u undo · q quit"
	}
	if m.asking {
		foot = append(foot, style(sgrBold, keys))
	} else {
		foot = append(foot, style(sgrDim, keys))
	}

	room := max(1, h-len(foot))
	if len(body) > room {
		m.top = min(m.top, curLine)
		if curLine < room {
			m.top = 0 // with the first section's title
		}
		m.top = max(m.top, curLine-room+1)
		m.top = min(m.top, len(body)-room)
		body = body[m.top : m.top+room]
	} else {
		m.top = 0
	}
	lines := append(body, foot...)
	if len(lines) > h { // a tiny window: the settings and keys matter most
		lines = append(lines[:max(0, h-1)], lines[len(lines)-1])
	}
	return lines
}

// fit cuts s to w columns, and keeps control characters (a folder name can
// hold them) off the terminal.
func fit(s string, w int) string {
	r := []rune(s)
	for i, c := range r {
		if unicode.IsControl(c) {
			r[i] = '?'
		}
	}
	if len(r) > w {
		r = append(r[:max(0, w-1)], '…')
	}
	return string(r)
}

// fitPath cuts a path at its start instead: its end tells folders apart.
func fitPath(s string, w int) string {
	name := strings.TrimLeft(s, " ")
	indent := len(s) - len(name)
	if r := []rune(name); indent+len(r) > w {
		name = "…" + string(r[len(r)-max(0, w-indent-1):])
	}
	return strings.Repeat(" ", indent) + name
}

func pad(s string, w int) string {
	return s + strings.Repeat(" ", max(0, w-utf8.RuneCountInString(s)))
}

func wrap(s string, w int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(s) {
		if line != "" && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) > w {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	return append(lines, line)
}

func (m *settingsUI) run(ctx context.Context, in, out int) error {
	old, err := term.MakeRaw(in)
	if err != nil {
		return err
	}
	defer term.Restore(in, old)
	defer enableVT()()
	fmt.Print("\x1b[?1049h\x1b[?25l") // a screen of its own, no cursor
	defer fmt.Print("\x1b[?25h\x1b[?1049l")

	type read struct {
		b   []byte
		err error
	}
	reads := make(chan read)
	go func() { // left behind at the end: the program exits right after
		for {
			b := make([]byte, 256)
			n, err := os.Stdin.Read(b)
			reads <- read{b[:n], err}
			if err != nil {
				return
			}
		}
	}()
	resize := time.NewTicker(250 * time.Millisecond) // Windows has no signal for it
	defer resize.Stop()

	var pending []byte
	var escape <-chan time.Time // when a lone ESC is the key, not a sequence
	w, h := 0, 0
	draw := func() {
		var b strings.Builder
		b.WriteString("\x1b[H")
		lines := m.view(w, h)
		for i, l := range lines {
			if i > 0 {
				b.WriteString("\r\n")
			}
			b.WriteString(l + "\x1b[K")
		}
		b.WriteString("\x1b[J")
		fmt.Print(b.String())
	}
	size := func() bool {
		nw, nh, err := term.GetSize(out)
		if err != nil || nw <= 0 || nh <= 0 {
			nw, nh = 80, 24
		}
		changed := nw != w || nh != h
		w, h = nw, nh
		return changed
	}
	size()
	draw()
	for !m.done {
		flush := false
		select {
		case <-ctx.Done():
			return nil
		case <-resize.C:
			if size() {
				draw()
			}
			continue
		case <-escape:
			flush = true
		case r := <-reads:
			pending = append(pending, r.b...)
			if r.err != nil {
				return errors.New("lost the terminal; unsaved changes were dropped")
			}
		}
		var keys []string
		keys, pending = decodeKeys(pending, flush)
		escape = nil
		if len(pending) > 0 {
			escape = time.After(50 * time.Millisecond)
		}
		for _, k := range keys {
			if !m.done {
				m.key(k)
			}
		}
		draw()
	}
	return nil
}

// decodeKeys turns terminal input into keys. What may be the start of a longer
// one is returned as rest, unless flush says nothing more is coming.
func decodeKeys(b []byte, flush bool) (keys []string, rest []byte) {
	for len(b) > 0 {
		c := b[0]
		if c == 0x1b && len(b) > 1 && (b[1] == '[' || b[1] == 'O') {
			end := 2
			for end < len(b) && (b[end] < 0x40 || b[end] > 0x7e) {
				end++
			}
			if end == len(b) {
				if flush {
					return keys, nil
				}
				return keys, b
			}
			switch b[end] {
			case 'A':
				keys = append(keys, keyUp)
			case 'B':
				keys = append(keys, keyDown)
			case 'C':
				keys = append(keys, keyRight)
			case 'D':
				keys = append(keys, keyLeft)
			}
			b = b[end+1:]
			continue
		}
		switch {
		case c == 0x1b:
			if len(b) == 1 && !flush {
				return keys, b
			}
			keys = append(keys, keyEsc)
		case c == '\r' || c == '\n':
			keys = append(keys, keyEnter)
		case c == 0x7f || c == 0x08:
			keys = append(keys, keyBack)
		case c == 0x03:
			keys = append(keys, keyCtrlC)
		case c == 0x15:
			keys = append(keys, keyCtrlU)
		case c < 0x20: // others do nothing
		default:
			if !utf8.FullRune(b) && !flush {
				return keys, b
			}
			r, n := utf8.DecodeRune(b)
			if r != utf8.RuneError {
				keys = append(keys, string(r))
			}
			b = b[n:]
			continue
		}
		b = b[1:]
	}
	return keys, nil
}
