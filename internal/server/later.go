package server

import (
	"context"
	"net/http"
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
func (s *Server) openAttentionCount(ctx context.Context) int                        { return 0 }
func (s *Server) repoCI(ctx context.Context, repoID int64) ([]CIStatus, error)      { return nil, nil }
func (s *Server) extraRoutes(mux *http.ServeMux)                                    {}

func hintAll() proto.Hint { return proto.Hint{All: true} }

func (s *Server) background(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cutoff := time.Now().Add(-90 * 24 * time.Hour).Unix()
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM checkout_events WHERE at < ?`, cutoff)
		case <-s.kick:
		}
	}
}
