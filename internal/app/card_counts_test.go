package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Jellyfin's and Emby's list of series comes without the numbers on its cards when they
// take too long to count: the fields are left out, never 0, and so is the date, which is
// that of the latest episode. The next opening has them.
func TestSeriesListsComeWithoutTheirLateNumbers(t *testing.T) {
	defer func(patience time.Duration) { cardCountsPatience = patience }(cardCountsPatience)
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{}, nil)
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	signedIn := begunIdentity{frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
		ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
			return viewer, time.Time{}, nil
		},
	}}
	aired := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -400)
	add := func(first int64) {
		for show := first; show < first+3; show++ {
			key := core.ShowKey(show)
			for _, title := range []core.Title{
				{Key: key, Type: core.TypeShow, Title: fmt.Sprint("Series ", show), Year: 2024, Language: "en", IDs: core.IDs{TMDB: show}, Released: aired},
				{Key: core.SeasonKey(show, 1), Type: core.TypeSeason, ShowKey: key, Season: 1, Title: "Season 1", Released: aired},
				{Key: core.EpisodeKey(show, 1, 1), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 1, Title: "One", Released: aired},
				{Key: core.EpisodeKey(show, 1, 2), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 2, Title: "Two", Released: aired},
			} {
				if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.state.ScrobbleMany(ctx, viewer.ID, []core.RatingKey{core.EpisodeKey(show, 1, 1)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(100)
	a.publishLibrarySections()
	shows := 3
	for app, f := range map[core.Protocol]frontend.Frontend{"jellyfin": mediabrowser.Jellyfin{MachineID: "late"}, "emby": mediabrowser.Emby{MachineID: "late"}} {
		t.Run(string(app), func(t *testing.T) {
			// Series that nobody has counted yet.
			add(int64(1000 * shows))
			shows += 3
			exp, err := a.newSurfaceExperience(app)
			if err != nil {
				t.Fatal(err)
			}
			inst, err := f.Mount(ctx, frontend.Host{Identity: signedIn, Sessions: frontendtest.Sessions{}, Experience: exp})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = inst.Close(context.Background()) }()
			h := catalogueDeadline(string(app), inst.Handler(), nil, nil, nil, nil)
			open := func(patience time.Duration) (items []map[string]any) {
				t.Helper()
				// A title that something else has read has its numbers already.
				if idle := a.catalog.BackgroundIdle(); idle != nil {
					<-idle
				}
				a.catalog.ClearTitleSnapshots()
				cardCountsPatience = patience
				r := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Series&SortBy=SortName&Limit=1000&Fields=ChildCount,RecursiveItemCount,DateCreated&EnableUserData=true", nil)
				r.Header.Set("X-Emby-Token", "fixture")
				r.Header.Set("X-Emby-Device-Id", "late")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var page struct{ Items []map[string]any }
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK || len(page.Items) != shows {
					t.Fatalf("%d series, want %d: %d %.300s", len(page.Items), shows, w.Code, w.Body)
				}
				return page.Items
			}
			numbers := func(item map[string]any) [4]any {
				state, _ := item["UserData"].(map[string]any)
				return [4]any{item["ChildCount"], item["RecursiveItemCount"], state["UnplayedItemCount"], item["DateCreated"] != nil}
			}
			without := 0
			for _, item := range open(0) {
				switch got := numbers(item); got {
				case [4]any{3: false}:
					without++
				case [4]any{1.0, 2.0, 1.0, true}: // something else had read this one
				default:
					t.Errorf("%v has the numbers %v, want none and no date", item["Name"], got)
				}
			}
			if without == 0 {
				t.Error("no series came without its numbers")
			}
			for _, item := range open(time.Hour) {
				if got := numbers(item); got != [4]any{1.0, 2.0, 1.0, true} {
					t.Errorf("%v has the numbers %v at the next opening, want 1 season, 2 episodes, 1 unwatched and a date", item["Name"], got)
				}
			}
		})
	}
}
