package gitx

import (
	"context"
	"fmt"
	"strings"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// History summarizes HEAD's first-parent history (see proto.History).
// First-parent keeps histories merged in from elsewhere (subtrees, unrelated
// merges) out of it. Returns nil for an unborn branch.
func History(ctx context.Context, dir string) (*proto.History, error) {
	out, err := Run(ctx, dir, "log", "--first-parent", "--no-show-signature", "-z",
		"--format=%at %s", fmt.Sprintf("--max-count=%d", proto.HistoryWalk), "HEAD", "--")
	if err != nil {
		if strings.Contains(err.Error(), "does not have any commits") || strings.Contains(err.Error(), "unknown revision") ||
			strings.Contains(err.Error(), "bad revision") {
			return nil, nil
		}
		return nil, err
	}
	return proto.SummarizeHistory(strings.Split(string(out), "\x00")), nil
}
