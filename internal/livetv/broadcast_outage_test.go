package livetv

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// While the database is away a viewer is judged by the rules last read. They
// still hold for what begins meanwhile, and count no longer than the outage.
func TestAViewersRulesThroughAnOutageOfTheDatabase(t *testing.T) {
	for _, tc := range []struct {
		name          string
		starts        bool   // the viewer comes only during the outage
		rating        string // of what is on during the outage
		taken         bool   // the channel is taken away meanwhile
		broken        bool   // the database is there, but fails
		during, after bool
	}{
		{name: "the same programme goes on", rating: "G", during: true, after: true},
		{name: "a programme above the viewer's limit begins", rating: "R"},
		{name: "the channel was taken away meanwhile", rating: "G", taken: true, during: true},
		{name: "somebody starts during it", starts: true, rating: "G", after: true},
		{name: "the database fails in another way", rating: "G", broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenMemory(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			database := store.NewAvailability(nil)
			s := testService(t, Options{DB: db, Database: database})
			c := testChannel()
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			u := core.User{ID: 2}
			if err := s.SavePolicy(t.Context(), Policy{UserID: u.ID, MaxRating: "PG"}); err != nil {
				t.Fatal(err)
			}
			ss := &session{ctx: t.Context(), user: u, ready: true, info: SessionInfo{ID: "viewer", UserID: u.ID, Channel: c}}
			sees := func(rating string) bool {
				tag := s.programmePolicy(t.Context(), Programme{Item: Item{Rating: rating}})
				return s.broadcastSegmentAllowed(t.Context(), ss, transcode.Segment{PolicyTags: []any{tag}})
			}
			if !tc.starts && !sees("G") {
				t.Fatal("refused before the outage")
			}
			if tc.taken {
				c.Enabled = false
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.broken {
				database.Fail(errors.New("connection refused"))
			}
			rename := func(from, to string) {
				t.Helper()
				if _, err := db.ExecContext(t.Context(), "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
					t.Fatal(err)
				}
			}
			rename("livetv_policies", "gone") // no read gets an answer
			if got := sees(tc.rating); got != tc.during {
				t.Errorf("during the outage the viewer sees it: %v, want %v", got, tc.during)
			}
			if tc.broken {
				return
			}
			rename("gone", "livetv_policies")
			database.OK()
			if got := sees(tc.rating); got != tc.after {
				t.Errorf("after the outage the viewer sees it: %v, want %v", got, tc.after)
			}
		})
	}
}
