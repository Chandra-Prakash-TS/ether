package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// failingGUIDs and failingMetadata read from a database that fails as often as fails says.
type failingGUIDs struct {
	frontend.LibraryGUIDs
	of    map[frontend.RatingKey]string
	fails *int
}

func (g failingGUIDs) ReadMany(context.Context, []frontend.RatingKey) (map[frontend.RatingKey]string, error) {
	if *g.fails > 0 {
		*g.fails--
		return map[frontend.RatingKey]string{}, errors.New("disk I/O error")
	}
	return g.of, nil
}

func (g failingGUIDs) CachedMany(ctx context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]string {
	of, _ := g.ReadMany(ctx, keys)
	return of
}

type failingMetadata struct {
	frontend.LibraryMetadata
	of    map[frontend.RatingKey]frontend.CachedMetadataOverlay
	fails *int
}

func (m failingMetadata) ReadMany(context.Context, []frontend.RatingKey) (map[frontend.RatingKey]frontend.CachedMetadataOverlay, error) {
	if *m.fails > 0 {
		*m.fails--
		return map[frontend.RatingKey]frontend.CachedMetadataOverlay{}, errors.New("disk I/O error")
	}
	return m.of, nil
}

func (m failingMetadata) CachedMany(ctx context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]frontend.CachedMetadataOverlay {
	of, _ := m.ReadMany(ctx, keys)
	return of
}

// What Plex says of a card could not be read. The card comes with the next page. A film
// without a proven identity is as before.
func TestCardThatCouldNotBeReadComesLater(t *testing.T) {
	first, second := core.MovieKey(1), core.MovieKey(2)
	friend := frontend.User{ID: 3, Username: "friend", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name        string
		user        *frontend.User
		guids, meta int // reads that fail
		then, later int // films shown
	}{
		{"read", &friend, 0, 0, 2, 2},
		{"the identity could not be read", &friend, 1, 0, 0, 2},
		{"the title could not be read", &friend, 0, 1, 1, 2},
		{"the owner", &ownerUser, 1, 1, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(func(d *testServerDeps) {
				use := true
				setDepsConfig(d, func() config.Config {
					c := config.Config{}
					c.Plex.Claimed, c.Plex.UsePlexMetadata = true, &use
					return c
				})
			})
			defer f.srv.Close()
			guidFails, metaFails := tc.guids, tc.meta
			overlay := frontend.CachedMetadataOverlay{GUID: "plex://movie/1", FetchedAt: time.Now()}
			overlay.ContentRating, overlay.Summary = "PG", "A film."
			f.srv.setPlexGUID(failingGUIDs{of: map[frontend.RatingKey]string{first: "plex://movie/1"}, fails: &guidFails})
			f.srv.setPlexMeta(failingMetadata{of: map[frontend.RatingKey]frontend.CachedMetadataOverlay{first: overlay}, fails: &metaFails})
			var titles []frontend.Title
			for _, key := range []frontend.RatingKey{first, second} {
				titles = append(titles, frontend.Title{Key: key, Type: core.TypeMovie, Title: "Film", ContentRating: "G", Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)})
			}
			for i, want := range []int{tc.then, tc.later} {
				ctx := withRequest(t.Context(), &Request{User: tc.user})
				got := f.srv.visibleTitles(ctx, tc.user, titles)
				if len(got) != want || tc.user == &friend && want == 1 && got[0].Key != second {
					t.Errorf("opening %d shows %v, want %d", i+1, got, want)
				}
			}
			guidFails, metaFails = tc.guids, tc.meta
			ctx := withRequest(t.Context(), &Request{User: tc.user})
			if got := f.srv.plexMetaRatingAllowed(ctx, tc.user, &titles[0]); got != (tc.user == &ownerUser || tc.guids+tc.meta == 0) {
				t.Errorf("opened by itself: %t", got)
			}
		})
	}
}

// A Home that lacks a card that could not be read is not kept. The card is there as soon as
// it can be read, also for who waits for the page.
func TestHomeIsNotKeptWithoutACardThatCouldNotBeRead(t *testing.T) {
	friend := frontend.User{ID: 3, Username: "friend", MaxContentRating: "PG"}
	synctest.Test(t, func(t *testing.T) {
		use, none, fails := true, 0, 1
		h := newHomeBuildFixture(t, func(d *testServerDeps) {
			setDepsConfig(d, func() config.Config {
				c := config.Config{}
				c.Plex.Claimed, c.Plex.UsePlexMetadata = true, &use
				return c
			})
		})
		defer h.srv.Close()
		key := core.MovieKey(1)
		overlay := frontend.CachedMetadataOverlay{GUID: "plex://movie/1", FetchedAt: time.Now()}
		overlay.ContentRating, overlay.Summary = "G", "A film."
		h.srv.setPlexGUID(failingGUIDs{of: map[frontend.RatingKey]string{key: "plex://movie/1"}, fails: &none})
		h.srv.setPlexMeta(failingMetadata{of: map[frontend.RatingKey]frontend.CachedMetadataOverlay{key: overlay}, fails: &fails})
		builds := 0
		for i := range 2 {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			ctx = withRequest(ctx, &Request{User: &friend, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
			w := httptest.NewRecorder()
			h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
				builds++
				row := model.Hub{HubIdentifier: "row", Metadata: []model.Metadata{{RatingKey: core.MovieKey(9).String(), Title: "Other"}}}
				for _, title := range h.srv.visibleTitles(ctx, &friend, []frontend.Title{h.catalog.titles[key]}) {
					row.Metadata = append(row.Metadata, model.Metadata{RatingKey: title.Key.String(), Title: "The film"})
				}
				return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{row}}}
			})
			cancel()
			if !strings.Contains(w.Body.String(), "The film") || builds != 2 {
				t.Errorf("opening %d after %d builds: %s", i+1, builds, w.Body)
			}
			time.Sleep(time.Second)
		}
	})
}
