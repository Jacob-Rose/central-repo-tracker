package agent

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/Jacob-Rose/stray/internal/proto"
)

// RepoFile is .stray.yml at a repo's root: settings that travel with
// the repo. It can only make reporting more private, never less, so a cloned
// repo can't opt your machine into sharing more than you chose.
//
//	privacy: meta      # off | meta | paths | stats (only lowers)
//	ignore: true       # same as privacy: off
//	name: my-project   # display name
type RepoFile struct {
	Privacy *proto.PrivacyLevel
	Name    string
}

const RepoFileName = ".stray.yml"

// ReadRepoFile parses the tiny YAML subset above (flat key: value lines).
func ReadRepoFile(dir string) *RepoFile {
	b, err := os.ReadFile(filepath.Join(dir, RepoFileName))
	if os.IsNotExist(err) {
		b, err = os.ReadFile(filepath.Join(dir, oldRepoFileName))
	}
	if err != nil || len(b) > 64<<10 {
		return nil
	}
	rf := &RepoFile{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, " #"); i >= 0 {
			line = line[:i]
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "privacy":
			if l, err := proto.ParsePrivacyLevel(strings.ToLower(v)); err == nil {
				rf.Privacy = &l
			}
		case "ignore":
			if v == "true" || v == "yes" {
				off := proto.PrivacyOff
				rf.Privacy = &off
			}
		case "name":
			if len(v) <= 100 {
				rf.Name = v
			}
		}
	}
	return rf
}
