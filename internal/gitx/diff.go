package gitx

import (
	"bytes"
	"context"
	"strconv"
	"strings"
)

// NumStat is per-file line counts; Added/Deleted are -1 for binary files.
type NumStat struct {
	Path    string
	Added   int
	Deleted int
}

// DiffNumstat returns unstaged (cached=false) or staged (cached=true) line counts.
func DiffNumstat(ctx context.Context, dir string, cached bool) ([]NumStat, error) {
	args := []string{"diff", "--numstat", "-z", "--no-renames"}
	if cached {
		args = append(args, "--cached")
	}
	out, err := Run(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	return ParseNumstat(out), nil
}

// ParseNumstat parses `--numstat -z --no-renames`: "added\tdeleted\tpath\0".
func ParseNumstat(out []byte) []NumStat {
	var res []NumStat
	for _, rec := range bytes.Split(out, []byte{0}) {
		f := strings.SplitN(string(rec), "\t", 3)
		if len(f) != 3 {
			continue
		}
		a, errA := strconv.Atoi(f[0])
		d, errD := strconv.Atoi(f[1])
		if errA != nil || errD != nil { // "-" for binary
			a, d = -1, -1
		}
		res = append(res, NumStat{Path: f[2], Added: a, Deleted: d})
	}
	return res
}
