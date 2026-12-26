package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// Somebody of whose name the query is only a part comes after all titles. Where
// titles fill the page nobody reads all their films to leave them out again; where
// there is room they are on it.
func TestPlexSearchLooksAtNobodyBehindAFullPage(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	const films = 34
	for i := range films + 6 {
		title := core.Title{Key: core.MovieKey(int64(700 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("Star %d", i), SortTitle: fmt.Sprintf("Star %d", i),
			Released: released, Year: 2020, Popularity: float64(90 - i), VoteCount: 1000}
		if i >= films {
			title.Title, title.SortTitle = fmt.Sprintf("Lake %d", i), fmt.Sprintf("Lake %d", i)
			title.Cast = []core.Person{{TMDB: 5, Name: "Ringo Starr"}}
		}
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.catalog.StoredSearchReady(ctx); err != nil {
		t.Fatal(err)
	}
	instance, mounted := a.frontends.registry.Instance(core.Protocol("plex"))
	if !mounted {
		var err error
		if instance, err = a.frontends.registry.Mount(ctx, core.Protocol("plex")); err != nil {
			t.Fatal(err)
		}
	}
	for limit, want := range map[int]bool{30: false, 60: true} {
		reqCtx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		r := httptest.NewRequest("GET", fmt.Sprintf("/library/search?query=star&limit=%d", limit), nil).WithContext(reqCtx)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", "owner-token")
		r.Header.Set("X-Plex-Client-Identifier", "people")
		w := httptest.NewRecorder()
		instance.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		if found := strings.Contains(w.Body.String(), "Ringo Starr"); found != want {
			t.Errorf("limit %d: the person is on the page: %v", limit, found)
		}
		read := false
		for _, statement := range stats.Statements() {
			read = read || strings.Contains(statement.SQL, "catalog_people pp")
		}
		if read != want {
			t.Errorf("limit %d: the films of people are read: %v", limit, read)
		}
	}
}
