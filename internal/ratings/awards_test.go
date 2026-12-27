package ratings

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAwardIsReadFromTheRatingAnswer(t *testing.T) {
	for line, want := range map[string]string{
		"Won 6 Oscars. 175 wins & 296 nominations total": AwardOscarWinner,
		"Nominated for 1 Oscar. 12 wins":                 AwardOscarNominee,
		"Nominated for 8 Primetime Emmys. 20 wins":       AwardEmmyNominee,
		"Won 1 Golden Globe. 3 wins & 9 nominations":     AwardGlobeWinner,
		"Won 2 BAFTA Film Awards. 10 wins":               "",
		"12 wins & 40 nominations":                       "",
		"N/A":                                            "",
	} {
		if got := omdbAward([]byte(`{"Response":"True","Awards":"` + line + `"}`)); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
	if got := mdblistAward([]byte(`{"keywords":[{"name":"space-opera"},{"name":"primetime-emmy-nominee"},"golden-globe-winner"]}`)); got != AwardGlobeWinner {
		t.Errorf("MDBList: %q", got)
	}

	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		_, _ = w.Write([]byte(`{"Response":"True","Awards":"Won 2 Oscars. 9 wins","Ratings":[{"Source":"Internet Movie Database","Value":"8/10"}]}`))
	}))
	defer srv.Close()
	s := New(db, Options{OMDbBaseURL: srv.URL, Client: srv.Client()})
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Provider: "omdb", APIKey: "k", Audience: "imdb", CacheHours: 1}); err != nil {
		t.Fatal(err)
	}
	seen := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000001"}}
	unseen := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000002"}}
	if _, err := s.Refresh(ctx, &seen); err != nil {
		t.Fatal(err)
	}
	got := s.Awards(ctx, []core.Title{seen, unseen})
	if len(got) != 1 || got[seen.Key] != AwardOscarWinner || asked != 1 {
		t.Fatalf("awards = %v after %d requests", got, asked)
	}
}
