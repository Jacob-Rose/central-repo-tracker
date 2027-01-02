package update

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLatestFollowsRenamedRepo(t *testing.T) {
	mux := http.NewServeMux()
	redirect := func(from, to string) {
		mux.HandleFunc(from, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, to, http.StatusMovedPermanently)
		})
	}
	redirect("/me/old/releases/latest", "/me/new/releases/latest")
	redirect("/me/new/releases/latest", "/me/new/releases/tag/v1.2.3")
	redirect("/me/empty/releases/latest", "/me/empty/releases")
	mux.HandleFunc("/me/empty/releases", func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := BaseURL
	BaseURL = srv.URL
	defer func() { BaseURL = old }()

	for _, repo := range []string{"me/old", "me/new"} {
		t.Setenv("STRAY_UPDATE_REPO", repo)
		if tag, err := Latest(context.Background()); err != nil || tag != "v1.2.3" {
			t.Errorf("%s: got %q, %v", repo, tag, err)
		}
	}
	t.Setenv("STRAY_UPDATE_REPO", "me/empty")
	if _, err := Latest(context.Background()); !errors.Is(err, ErrNoRelease) {
		t.Errorf("no release: got %v", err)
	}
}
