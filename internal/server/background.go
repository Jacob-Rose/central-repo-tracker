package server

import (
	"context"
	"time"

	"github.com/Jacob-Rose/central-repo-tracker/internal/proto"
)

// Pieces filled in by later phases.

type ForgeRepo struct {
	Host, FullName, URL, DefaultBranch string
	Private, Archived, Fork, Mirror    bool
	PushedAt                           int64
	own                                bool // from a user's account, not an org-wide one
}

func hintAll() proto.Hint { return proto.Hint{All: true} }

func (s *Server) background(ctx context.Context) {
	for _, job := range []func(context.Context){
		s.dailyBackup,
		s.undoNameJoins,
		s.pollForges,
		s.runCompares, // also joins forge copies; a replayed database gets it at once
		s.runRules,
	} {
		if ctx.Err() != nil {
			return
		}
		job(ctx)
	}
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// Time-based rules (dirty for N days, idle worktrees) need a clock tick.
			s.pollForges(ctx)
			cutoff := time.Now().Add(-90 * 24 * time.Hour).Unix()
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM checkout_events WHERE at < ?`, cutoff)
			s.dailyBackup(ctx)
		case <-s.kick:
			// Debounce bursts of ingests into one evaluation.
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			select {
			case <-s.kick:
			default:
			}
		}
		s.runCompares(ctx)
		if ctx.Err() != nil {
			return
		}
		s.runRules(ctx)
	}
}
