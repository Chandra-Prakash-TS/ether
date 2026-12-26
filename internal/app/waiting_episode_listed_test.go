package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// An aired episode that nobody has a copy of stands in no app: not in its season, not in
// its series, not behind a link. Only an owner who wants to see what is still to come has
// it there, without anything to play. The setting counts at once, both ways.
func TestAWaitingEpisodeIsListedOnlyWithWhatIsStillToCome(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "127.0.0.1", Port: 1}}
		c.Indexers = []config.Indexer{{ID: "feed", Name: "Feed", URL: "http://127.0.0.1:1", APIKey: "x", Enabled: true}}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const id = 90211
	day := time.Now().UTC().Truncate(24 * time.Hour)
	show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Copper Harbour", Year: 2025, Language: "en", IDs: core.IDs{TMDB: id}, Released: day.AddDate(-1, 0, 0), LeafCount: 4}
	put := func(title core.Title) {
		t.Helper()
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	put(show)
	episode := func(season, n int, name string, released time.Time) {
		put(core.Title{Key: core.EpisodeKey(id, season, n), Type: core.TypeEpisode, ShowKey: show.Key, ParentKey: core.SeasonKey(id, season), ShowTitle: show.Title, ShowYear: 2025, ShowIDs: show.IDs,
			Season: season, Episode: n, Title: name, Language: "en", Year: released.Year(), Released: released, Runtime: 45 * time.Minute})
	}
	put(core.Title{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show.Key, ShowTitle: show.Title, Season: 1, Title: "Season 1", Released: day.AddDate(0, 0, -40), ChildCount: 3})
	put(core.Title{Key: core.SeasonKey(id, 2), Type: core.TypeSeason, ShowKey: show.Key, ShowTitle: show.Title, Season: 2, Title: "Season 2", Released: day, ChildCount: 1})
	episode(1, 1, "Reel Old", day.AddDate(0, 0, -40))
	episode(1, 2, "Reel Ready", day)
	episode(1, 3, "Reel Waiting", day)
	episode(2, 1, "Reel Alone", day)
	ready, err := a.catalog.CachedTitle(ctx, core.EpisodeKey(id, 1, 2))
	if err != nil {
		t.Fatal(err)
	}
	a.availability.Observe(ctx, ready, core.Release{ID: "copy", Name: "Copper.Harbour.S01E02.1080p.WEB-DL.H.264-QUAY", Indexer: "Feed",
		NZBURL: "https://example.invalid/x", Size: 2 << 30, Protocol: core.ProtocolUsenet, PubDate: time.Now().Add(-2 * time.Hour)})
	a.publishLibrarySections()
	ask := mountApps(t, a, viewer)
	guid := ids.RatingKeyGUID
	series, season, waiting := guid(show.Key), guid(core.SeasonKey(id, 1)), guid(core.EpisodeKey(id, 1, 3))
	const search = `{"mode":"typeahead","intent":"submitted","generation":1,"cursor":"","idempotencyKey":"waiting","query":"Copper Harbour"}`
	_, found := ask("vela", "POST", "/vela/v0/search", search)
	velaSeries := idNamed(t, found, show.Title)
	_, found = ask("vela", "GET", "/vela/v0/titles/"+velaSeries+"/children", "")
	velaSeason := idNamed(t, found, "Season 1")

	type list struct{ app, path string }
	lists := []list{
		{"plex", "/library/metadata/" + core.SeasonKey(id, 1).String() + "/children"},
		{"plex", "/library/metadata/" + core.SeasonKey(id, 2).String() + "/children"},
		{"plex", "/library/metadata/" + show.Key.String() + "/allLeaves"},
		{"vela", "/vela/v0/titles/" + velaSeason + "/children"},
		{"silo", "/api/v2/catalog/series/" + series + "/seasons/1/episodes"},
		{"silo", "/api/v2/catalog/series/" + series + "/seasons/2/episodes"},
	}
	for _, app := range []string{"jellyfin", "emby"} {
		for _, path := range []string{"/Shows/" + series + "/Episodes", "/Shows/" + series + "/Episodes?SeasonId=" + season, "/Shows/" + series + "/Episodes?SeasonId=" + season + "&Limit=20",
			"/Shows/" + series + "/Episodes?Season=2", "/Items?ParentId=" + season, "/Items?Recursive=true&IncludeItemTypes=Episode&ParentId=" + series} {
			lists = append(lists, list{app, path})
		}
	}
	names := func(body string) (out []string) {
		for _, name := range []string{"Reel Old", "Reel Ready", "Reel Waiting", "Reel Alone"} {
			if strings.Contains(body, name) {
				out = append(out, name)
			}
		}
		return out
	}
	check := func(when string, listed bool) {
		t.Helper()
		seen := map[string]bool{}
		for _, l := range lists {
			code, body := ask(l.app, "GET", l.path, "")
			got := names(body)
			if code != 200 {
				t.Errorf("%s, %s %s: %d", when, l.app, l.path, code)
			}
			hasWaiting := slices.Contains(got, "Reel Waiting") || slices.Contains(got, "Reel Alone")
			seen[l.app] = seen[l.app] || hasWaiting
			if hasWaiting && !listed {
				t.Errorf("%s, %s %s has an episode that waits: %v", when, l.app, l.path, got)
			}
			if l.app != "jellyfin" && l.app != "emby" {
				continue
			}
			var page struct {
				Items            []json.RawMessage
				TotalRecordCount int
			}
			if err := json.Unmarshal([]byte(body), &page); err != nil || page.TotalRecordCount != len(page.Items) {
				t.Errorf("%s, %s %s: %d items and a total of %d, %v", when, l.app, l.path, len(page.Items), page.TotalRecordCount, err)
			}
			join := "?"
			if strings.Contains(l.path, "?") {
				join = "&"
			}
			for _, without := range []string{"isMissing=false", "IsVirtualUnaired=false&IsMissing=false"} {
				_, body = ask(l.app, "GET", l.path+join+without, "")
				if got := names(body); slices.Contains(got, "Reel Waiting") || slices.Contains(got, "Reel Alone") {
					t.Errorf("%s, %s %s with %s: %v", when, l.app, l.path, without, got)
				}
			}
		}
		for _, l := range []list{{"plex", "/library/metadata/" + core.EpisodeKey(id, 1, 3).String()}, {"jellyfin", "/Items/" + waiting}, {"emby", "/Items/" + waiting}, {"silo", "/api/v2/catalog/items/" + waiting}} {
			code, body := ask(l.app, "GET", l.path, "")
			if opens := code == 200 && strings.Contains(body, "Reel Waiting"); opens != listed {
				t.Errorf("%s, %s: the page of an episode that waits: %d %.200s", when, l.app, code, body)
			}
			if listed && !seen[l.app] {
				t.Errorf("%s, %s lists no episode that waits", when, l.app)
			}
		}
		for _, n := range []int{1, 2} {
			_, body := ask("plex", "GET", "/library/metadata/"+core.SeasonKey(id, n).String(), "")
			var answer struct {
				MediaContainer struct{ Metadata []struct{ LeafCount int } }
			}
			if err := json.Unmarshal([]byte(body), &answer); err != nil {
				t.Fatal(err)
			}
			for _, md := range answer.MediaContainer.Metadata {
				if want := map[int]int{1: 2, 2: 0}[n]; md.LeafCount != want {
					t.Errorf("%s: season %d counts %d episodes, want %d", when, n, md.LeafCount, want)
				}
			}
		}
	}
	set := func(on bool) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error { c.Catalog.ShowUpcomingEpisodes = on; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	check("off", false)
	set(true)
	check("on", true)
	set(false)
	check("off again", false)
}
