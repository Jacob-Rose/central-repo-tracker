package gitx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Graph returns the newest max commits reachable from HEAD, local branches
// and remote-tracking refs, newest first (by commit date, children before
// parents). Subjects are included only when subjects is set. Returns nil for
// a repo with no commits.
func Graph(ctx context.Context, dir string, max int, subjects bool) ([]proto.GraphCommit, error) {
	format := "--format=%H%x1f%P%x1f%ct"
	if subjects {
		format += "%x1f%s"
	}
	out, err := Run(ctx, dir, "log", "--no-show-signature", "-z", "--date-order", format,
		fmt.Sprintf("--max-count=%d", max), "--branches", "--remotes", "HEAD", "--")
	if err != nil {
		if strings.Contains(err.Error(), "does not have any commits") || strings.Contains(err.Error(), "unknown revision") ||
			strings.Contains(err.Error(), "bad revision") {
			return nil, nil
		}
		return nil, err
	}
	return ParseGraph(out), nil
}

// ParseGraph parses Graph's git log output.
func ParseGraph(out []byte) []proto.GraphCommit {
	var cs []proto.GraphCommit
	for _, rec := range strings.Split(string(out), "\x00") {
		f := strings.Split(strings.TrimLeft(rec, "\n"), "\x1f")
		if len(f) < 3 || f[0] == "" {
			continue
		}
		c := proto.GraphCommit{OID: f[0], Parents: strings.Fields(f[1])}
		c.At, _ = strconv.ParseInt(f[2], 10, 64)
		if len(f) > 3 {
			c.Subject = truncUTF8(f[3], proto.MaxGraphSubject)
		}
		cs = append(cs, c)
	}
	return cs
}

func truncUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
