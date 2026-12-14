package server

import (
	"context"
	"time"

	"repotracker/internal/proto"
)

// Pieces filled in by later phases.

type ForgeRepo struct {
	Host, FullName, URL, DefaultBranch string
	Private, Archived, Fork            bool
	PushedAt                           int64
}

type CIStatus struct {
	Branch, SHA, Status, URL string
	At                       int64
}

func (s *Server) attachForge(ctx context.Context, cos []*Checkout) error            { return nil }
func (s *Server) attachForgeRepos(ctx context.Context, repos map[int64]*Repo) error { return nil }
func (s *Server) repoCI(ctx context.Context, repoID int64) ([]CIStatus, error)      { return nil, nil }
func (s *Server) notify(ctx context.Context, items []Item)                          {}

func hintAll() proto.Hint { return proto.Hint{All: true} }

func (s *Server) background(ctx context.Context) {
	s.runRules(ctx)
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// Time-based rules (dirty for N days, idle worktrees) need a clock tick.
			cutoff := time.Now().Add(-90 * 24 * time.Hour).Unix()
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM checkout_events WHERE at < ?`, cutoff)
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
		s.runRules(ctx)
	}
}
