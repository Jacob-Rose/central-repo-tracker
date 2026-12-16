package proto

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
)

// History summarizes a checkout's recent first-parent history so the server
// can recognize two copies of one project without comparing names or
// remotes, including a copy that is thousands of commits behind the other.
//
// Each commit is reduced to a fingerprint: a hash of its author time and
// subject, not its OID, so a copy whose history was rebased or re-imported
// (new OIDs, same commits) still matches. It reveals no more than an OID.
//
// Samples pick commits by fingerprint, so copies pick the same commits from
// the history they share. Level 0 holds the newest commits; each further
// level keeps 1 in 16 of the level before, reaching 16x further back. Copies
// sharing any sample at a level are candidates. Projects that only started
// from the same template share samples too, so Bloom confirms: a Bloom
// filter of every walked commit, in which one copy's newest commits must
// appear for it to be (an out-of-date version of) the other.
type History struct {
	Samples [][]string `json:"samples"`         // per level, newest first
	Bloom   []byte     `json:"bloom,omitempty"` // over all walked commits
}

const (
	HistoryPerLevel = 8
	HistoryLevels   = 4 // every commit, 1/16, 1/256, 1/4096
	// HistoryWalk bounds the commits summarized, and so how far behind a
	// copy can be and still match.
	HistoryWalk = 10000
	// HistoryDiverge is how many commits of its own a copy may have beyond
	// the other's history (unpushed work on a stale copy) and still match.
	HistoryDiverge = 8
	// historyRun consecutive commits must all be in the other's Bloom
	// filter, which makes a false match (~1% per commit) vanishingly rare.
	historyRun = 4
	// Level 0 holds enough newest commits to look for a run that starts
	// within HistoryDiverge.
	historyNewest = HistoryDiverge + historyRun

	bloomBitsPerItem = 10 // ~1% false positives at bloomHashes
	bloomHashes      = 7
)

// HistoryFingerprint is the fingerprint of a commit with this author time
// (unix seconds, as text) and subject, and the highest level that samples it.
func HistoryFingerprint(authorTime, subject string) (fp string, level int) {
	sum := sha256.Sum256([]byte(authorTime + "\x00" + subject))
	v := binary.BigEndian.Uint32(sum[28:])
	for level = 0; level < HistoryLevels-1 && v%16 == 0; level++ {
		v /= 16
	}
	return hex.EncodeToString(sum[:8]), level
}

// SummarizeHistory builds a History from "authortime subject" lines, newest
// first. Returns nil for no commits.
func SummarizeHistory(lines []string) *History {
	var fps []string
	levels := make([][]string, HistoryLevels)
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if len(fps) == HistoryWalk {
			break
		}
		at, subj, _ := strings.Cut(l, " ")
		fp, top := HistoryFingerprint(at, subj)
		fps = append(fps, fp)
		for lv := 0; lv <= top; lv++ {
			if lv == 0 && len(levels[0]) < historyNewest || lv > 0 && len(levels[lv]) < HistoryPerLevel {
				levels[lv] = append(levels[lv], fp)
			}
		}
	}
	if len(fps) == 0 {
		return nil
	}
	for len(levels[len(levels)-1]) == 0 {
		levels = levels[:len(levels)-1]
	}
	bits := max(64, len(fps)*bloomBitsPerItem)
	bloom := make([]byte, (bits+7)/8)
	for _, fp := range fps {
		for _, i := range bloomIndexes(fp, len(bloom)*8) {
			bloom[i/8] |= 1 << (i % 8)
		}
	}
	return &History{Samples: levels, Bloom: bloom}
}

func bloomIndexes(fp string, bits int) []int {
	b, err := hex.DecodeString(fp)
	if err != nil || len(b) < 8 {
		return nil
	}
	h1 := uint64(binary.BigEndian.Uint32(b[:4]))
	h2 := uint64(binary.BigEndian.Uint32(b[4:8])) | 1
	out := make([]int, bloomHashes)
	for i := range out {
		out[i] = int((h1 + uint64(i)*h2) % uint64(bits))
	}
	return out
}

// Has reports whether fp is (probably) among the summarized commits.
func (h *History) Has(fp string) bool {
	if h == nil || len(h.Bloom) == 0 {
		return false
	}
	idx := bloomIndexes(fp, len(h.Bloom)*8)
	if idx == nil {
		return false
	}
	for _, i := range idx {
		if h.Bloom[i/8]&(1<<(i%8)) == 0 {
			return false
		}
	}
	return true
}

// Candidate reports whether the two histories share a sample at some level:
// cheap, and true for copies that are near each other. (Copies far apart may
// share none; callers also try copies sharing a root commit.)
func (h *History) Candidate(o *History) bool {
	if h == nil || o == nil {
		return false
	}
	for lv := range min(len(h.Samples), len(o.Samples)) {
		for _, fp := range h.Samples[lv] {
			if slices.Contains(o.Samples[lv], fp) {
				return true
			}
		}
	}
	return false
}

// SameProject reports whether one history is the other's, possibly out of
// date by up to HistoryWalk commits, possibly with up to HistoryDiverge
// commits of its own: one copy's newest commits are in the other's history.
func (h *History) SameProject(o *History) bool {
	return h != nil && o != nil && (h.newestIn(o) || o.newestIn(h))
}

// newestIn reports whether a run of historyRun consecutive commits starting
// within h's newest HistoryDiverge+1 is in o. Histories shorter than a run
// never match: a commit or three (an "Initial commit" made by a script in
// several repos at once) is too little to tell projects apart.
func (h *History) newestIn(o *History) bool {
	if len(h.Samples) == 0 {
		return false
	}
	newest := h.Samples[0]
	for start := 0; start <= HistoryDiverge && start+historyRun <= len(newest); start++ {
		run := true
		for _, fp := range newest[start : start+historyRun] {
			if !o.Has(fp) {
				run = false
				break
			}
		}
		if run {
			return true
		}
	}
	return false
}
