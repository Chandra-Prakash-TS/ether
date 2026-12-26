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

// A title that has just become one for adults is not shown, whatever the search
// knew a moment ago and whatever an app wants to read of it.
func TestSearchLeavesOutATitleThatHasJustBecomeAdult(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var ranks []rootSearchRank
	for i := range 2 {
		key := core.MovieKey(int64(i + 1))
		if err := c.upsertMany(ctx, []core.Title{{Key: key, Type: core.TypeMovie, Title: "Pine", Released: time.Unix(1_000_000_000, 0)}}, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		ranks = append(ranks, rootSearchRank{key: key})
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET adult=1 WHERE key=?`, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	for name, asked := range map[string]context.Context{
		"all facts": ctx,
		"cards":     core.WithSearchCardFacts(ctx),
		"summary":   core.WithSearchSummaryFacts(ctx),
	} {
		page, err := c.hydrateSearchRanks(asked, "pine", core.CanonicalSearchPage{}, ranks)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].Key != core.MovieKey(2) {
			t.Errorf("%s: shown are %+v", name, page.Items)
		}
	}
}

// A search that joins a reading which is just being given up reads itself.
func TestSearchThatJoinsAReadingGivenUpStillAnswers(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	if err := c.upsertMany(ctx, []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Pine", ContentRating: "PG", Released: time.Unix(1_000_000_000, 0)}},
		upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("the search is not ready: %v", err)
	}
	child := core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7, MaxContentRating: "PG"}))
	filters := []core.Filter{{Type: core.TypeMovie, MaxContentRating: "PG"}}
	policy, args, err := c.searchRootAdmission(child, filtersOf(filters, rootKinds), "t.key")
	if err != nil {
		t.Fatal(err)
	}
	key, err := c.policyKey(child, rootKinds, policy, args)
	if err != nil {
		t.Fatal(err)
	}
	sets, givenUp := &c.viewerSets, &viewerReading{done: make(chan struct{})}
	sets.reading, sets.sets = map[string]*viewerReading{key: givenUp}, map[string]*viewerSet{}
	go func() {
		for givenUp.wait.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		sets.mu.Lock()
		delete(sets.reading, key)
		givenUp.err = context.Canceled
		sets.mu.Unlock()
		close(givenUp.done)
	}()
	c.searchJudge = searchJudgeLimits{oneByOne: -1, noExceptions: true}
	page, _, err := c.StoredRootSearchPage(child, "pine", []core.MediaType{core.TypeMovie}, filters, core.SearchPageOrder{TotalWait: time.Minute}, 0, 5, nil, nil, nil, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("%d of %d titles, %v", len(page.Items), page.Total, err)
	}
}

// Where a few of the first titles are not for the viewer, a page asks about some
// more to fill their places, not about four times as many again.
func TestPageAsksOnlyForTheMissingTitles(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i := range 400 {
		title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("The Pine %d", i), Released: time.Unix(1_000_000_000, 0),
			Popularity: float64(900 - i), VoteCount: 1000, ContentRating: "PG"}
		if i%10 == 3 {
			title.Released = c.now().AddDate(1, 0, 0)
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	child := core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7, MaxContentRating: "PG"}))
	m, err := c.matchTitles(child, parseSearchQuery("the pine"), []core.MediaType{core.TypeMovie}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := c.admissionOf(child, m, []core.Filter{{Type: core.TypeMovie, MaxContentRating: "PG"}})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := m.all(child)
	if err != nil {
		t.Fatal(err)
	}
	found, _, err := c.firstMatches(child, m, hits, nil, viewer, 55)
	if err != nil || len(found) != 55 {
		t.Fatalf("%d titles, %v", len(found), err)
	}
	if m.cost.asked > 75 {
		t.Errorf("it was asked about %d titles to show 55", m.cost.asked)
	}
}

// A title from outside the library that the library has under another number is
// shown once, as the library's, and one that is not on the page is not looked up.
func TestTitleFromOutsideIsLookedUpOnlyWhenItIsShown(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	ctx := core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7}))
	released := time.Unix(1_000_000_000, 0)
	own := core.MovieKey(core.AllocatedTitleBase + 5)
	if err := s.upsertMany(ctx, []core.Title{{Key: own, Type: core.TypeMovie, IDs: core.IDs{TMDB: 77}, Title: "Quiet Harbour", Released: released}}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	s.follow()
	outside := core.Title{Key: core.MovieKey(77), Type: core.TypeMovie, IDs: core.IDs{TMDB: 77}, Title: "Quiet Harbour", Released: released, SearchOutside: true, SearchScore: 0.9}
	if s.notStored(own) || !s.notStored(outside.Key) {
		t.Fatal("the memory does not say what is stored")
	}
	unchecked := map[core.RatingKey]bool{}
	if keys, err := s.liveSearchKeys(ctx, []core.Title{outside}, unchecked); err != nil || keys[0] != outside.Key || !unchecked[outside.Key] {
		t.Fatalf("%v %v %v", keys, unchecked, err)
	}
	filters := []core.Filter{{Type: core.TypeMovie}}
	m, err := s.matchTitles(ctx, parseSearchQuery("quiet"), []core.MediaType{core.TypeMovie}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.readSearchRootPage(context.WithValue(ctx, titleMatchesKey{}, m), "quiet", nil, []core.Title{outside}, filters, nil, core.SearchPageOrder{NoTotal: true}, 0, 10, nil)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("shown are %d titles, %v", len(page.Items), err)
	}
}
