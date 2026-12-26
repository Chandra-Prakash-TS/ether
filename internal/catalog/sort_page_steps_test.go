package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// sortPageFixture holds films, and series with a season and an episode each. A fifth
// of them has no date, year, length, rating or age rating, and no two that have share
// a value: an order has nothing to sort but the page.
func sortPageFixture(t *testing.T, n int) *Catalog {
	t.Helper()
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i := range n {
		age := []string{"", "PG", "G", "PG-13", "R"}[i%5]
		id := int64(100 + i)
		released := c.now().Add(-time.Duration(i+1) * time.Hour)
		titles = append(titles,
			core.Title{Key: core.MovieKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeMovie, ContentRating: age, Title: fmt.Sprintf("Film %06d", i*7919%n), Released: released},
			core.Title{Key: core.ShowKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeShow, ContentRating: age, Title: fmt.Sprintf("Series %06d", i*7919%n), Released: released},
			core.Title{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ContentRating: age, ShowKey: core.ShowKey(id), Season: 1, ChildCount: 1, Title: "Season 1", Released: released},
			core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ContentRating: age, ShowKey: core.ShowKey(id), Season: 1, Episode: 1, Title: "Episode", Released: released})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=1000+key%100000,
		sort_title=printf('%09d',(key/10000*7919+key)%1000003),
		year=CASE WHEN released_ts/3600%5=0 THEN 0 ELSE 1000+abs(released_ts/3600)%100000 END,
		runtime_sec=CASE WHEN released_ts/3600%5=0 THEN 0 ELSE abs(released_ts/3600)%100000 END,
		rating=CASE WHEN released_ts/3600%5=0 THEN 0 ELSE abs(released_ts/3600)%100000 END,
		popularity=CASE WHEN released_ts/3600%5=0 THEN 0 ELSE abs(released_ts/3600)%100000 END`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	return c
}

// The first page by title and by date costs what it shows, not what the library holds.
func TestFirstPageByTitleAndDateCostsWhatItShows(t *testing.T) {
	steps := func(n int) map[string]int64 {
		c := sortPageFixture(t, n)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		out := map[string]int64{}
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode} {
			for _, sort := range []core.SortOrder{core.SortTitle, core.SortAdded, core.SortReleased} {
				for _, desc := range []bool{false, true} {
					for _, app := range []string{"console", "client"} {
						for _, limit := range []string{"", "PG-13"} {
							ctx := t.Context()
							if app == "client" {
								ctx = core.WithClientCatalogueCount(ctx)
							}
							measured, stats := store.WithQueryStats(ctx)
							q := core.BrowseQuery{Sort: sort, Desc: desc, Limit: 10, NoTotal: true, Filter: core.Filter{Type: typ, MaxContentRating: limit}}
							page, err := browseAnyType(measured, c, q)
							if err != nil {
								t.Fatal(err)
							}
							name := fmt.Sprintf("%s %s descending=%t %s limit=%q", typ, sort, desc, app, limit)
							if limit == "" && len(page.Items) != 10 {
								t.Fatalf("%s: %d titles", name, len(page.Items))
							}
							for _, stmt := range stats.Statements() {
								for _, args := range stmt.Args {
									n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, args)
									if err != nil {
										t.Fatal(err)
									}
									out[name] += n
								}
							}
						}
					}
				}
			}
		}
		return out
	}
	small, large := steps(150), steps(1500)
	for _, order := range slices.Sorted(maps.Keys(small)) {
		if n := small[order]; large[order] > 2*n {
			t.Errorf("%s: %d steps with 150 of each, %d with 1,500", order, n, large[order])
		}
	}
}

func browseAnyType(ctx context.Context, c *Catalog, q core.BrowseQuery) (core.Page, error) {
	return c.Browse(ctx, q)
}
