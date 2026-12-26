package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A film that the viewer has watched stands before the equals of the same
// actor, and only the films near the page are looked up for that.
func TestWatchedFilmOfAnActorStandsBeforeItsEquals(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	const films = 300
	var titles []core.Title
	for i := range films {
		// Eight are as good as equally well known, the others far less.
		popularity, votes := 200-float64(i)/1000, 20000
		if i >= 8 {
			popularity, votes = float64(films-i)/100, 10
		}
		titles = append(titles, core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("Lake %d", i),
			Released: time.Unix(1_000_000_000, 0), Popularity: popularity, VoteCount: votes})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for i := range films {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,kind) VALUES (?,42,'Orla Quint','cast')`, core.MovieKey(int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("the search is not ready: %v", err)
	}
	watched, asked := core.MovieKey(4), 0
	viewer := core.WithSearchAffinity(core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7})),
		func(_ context.Context, keys []core.RatingKey) map[core.RatingKey]int {
			asked += len(keys)
			return map[core.RatingKey]int{watched: core.AffinityViewer}
		})
	var inMemory []core.RatingKey
	for _, noTotal := range []bool{true, false} {
		asked = 0
		page, handled, err := c.StoredRootSearchPage(viewer, "orla quint", []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}},
			core.SearchPageOrder{NoTotal: noTotal}, 0, 5, nil, nil, nil, nil)
		if err != nil || !handled || len(page.Items) != 5 {
			t.Fatalf("handled %v, %d films, %v", handled, len(page.Items), err)
		}
		var keys []core.RatingKey
		for _, title := range page.Items {
			keys = append(keys, title.Key)
		}
		if keys[0] != watched {
			t.Errorf("without a total %v: %v, want the watched film %d first", noTotal, keys, watched)
		}
		if asked == 0 || asked >= films/2 {
			t.Errorf("without a total %v: it was asked of %d films whether they are watched", noTotal, asked)
		}
		if inMemory != nil && !slices.Equal(keys, inMemory) {
			t.Errorf("with a total %v, without %v", keys, inMemory)
		}
		inMemory = keys
	}
}
