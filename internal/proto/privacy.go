package proto

import "fmt"

// PrivacyLevel controls what leaves a device for a checkout. Levels are ordered:
// each one includes everything the levels below it send.
type PrivacyLevel int

const (
	PrivacyOff   PrivacyLevel = iota // checkout is invisible to the server
	PrivacyMeta                      // branches, SHAs, counts, timestamps
	PrivacyPaths                     // + file paths with status codes, commit subjects (default)
	PrivacyStats                     // + per-file added/deleted line counts
)

const DefaultPrivacy = PrivacyPaths

var privacyNames = [...]string{"off", "meta", "paths", "stats"}

func (p PrivacyLevel) String() string {
	if p < PrivacyOff || p > PrivacyStats {
		return fmt.Sprintf("PrivacyLevel(%d)", int(p))
	}
	return privacyNames[p]
}

func ParsePrivacyLevel(s string) (PrivacyLevel, error) {
	for i, n := range privacyNames {
		if n == s {
			return PrivacyLevel(i), nil
		}
	}
	return 0, fmt.Errorf("unknown privacy level %q (want off|meta|paths|stats)", s)
}

// Lower applies an override that may only reduce the level. A committed
// .repo-tracker.yml uses this: it can make a repo more private, never less.
func (p PrivacyLevel) Lower(override PrivacyLevel) PrivacyLevel {
	return min(p, override)
}

func (p PrivacyLevel) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

func (p *PrivacyLevel) UnmarshalText(b []byte) error {
	v, err := ParsePrivacyLevel(string(b))
	if err != nil {
		return err
	}
	*p = v
	return nil
}
