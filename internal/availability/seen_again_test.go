package availability

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// written is what tells a stored row from the one before: on PostgreSQL also a row that
// was only locked, on SQLite how many rows were written at all.
func (x *fixture) written(t *testing.T) (rows map[string]string, total int64) {
	t.Helper()
	ctx, state := t.Context(), "''"
	if store.DialectOf(x.s.db) == store.Postgres {
		state = "ctid::text||' '||xmin::text||' '||xmax::text"
	} else if err := x.s.db.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	rows = map[string]string{}
	for _, query := range []string{
		`SELECT 'item '||id,CAST(seen_at AS TEXT)||' '||policy_digest||' '||payload||' '||` + state + ` FROM availability_feed_items`,
		`SELECT 'copy '||id||' '||CAST(rating_key AS TEXT),CAST(last_seen AS TEXT)||' '||CAST(revision AS TEXT)||' '||policy_digest||' '||payload||' '||` + state + ` FROM availability_releases`,
	} {
		found, err := x.s.db.QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		for found.Next() {
			var id, row string
			if err := found.Scan(&id, &row); err != nil {
				t.Fatal(err)
			}
			rows[id] = row
		}
		found.Close()
	}
	return rows, total
}

// A feed lists the same copies with every poll. Only what has something new to say is
// written, and the time of the others once an hour.
func TestAPageThatIsReadAgainWritesNothing(t *testing.T) {
	x := setup(t)
	x.c.Availability.CatchUp, x.c.Availability.Verify = false, false
	// One release belongs to three titles, another one to a single title.
	for n, name := range []string{"Whole Orchard", "Whole Orchard", "Whole Orchard", "Copper Field"} {
		key := core.MovieKey(int64(10 + n))
		x.cat.titles[key] = core.Title{Key: key, Type: core.TypeMovie, Title: name, Year: 2020, Released: x.now.Add(-time.Hour)}
	}
	posts := []core.Release{{ID: "whole", Name: "Whole Orchard"}, {ID: "copper", Name: "Copper Field"}}
	for n := range 20 {
		posts = append(posts, core.Release{ID: fmt.Sprint("other", n), Name: fmt.Sprint("Unheard Quarry ", n)})
	}
	for i := range posts {
		posts[i].Indexer, posts[i].NZBURL, posts[i].Size, posts[i].PubDate = "Fake", "https://feed.invalid/"+posts[i].ID, 2<<30, x.now
	}
	x.f.pages = [][]core.Release{posts}
	poll := func() (changed []string, total int64) {
		t.Helper()
		before, from := x.written(t)
		if err := x.s.syncFeed(t.Context(), x.f.sources[0], true); err != nil {
			t.Fatal(err)
		}
		after, to := x.written(t)
		for id, row := range after {
			if before[id] != row {
				changed = append(changed, id)
			}
		}
		if len(before) > len(after) {
			t.Error("rows are gone")
		}
		return changed, to - from
	}
	began := x.now
	if first, _ := poll(); len(first) != 22+4 {
		t.Fatalf("the first time %d rows are written, want 22 items and 4 copies: %v", len(first), first)
	}
	quiet := func(why string) {
		t.Helper()
		// The poll itself is noted: when, and how far.
		if changed, total := poll(); len(changed) != 0 || total > 3 {
			t.Errorf("%s: %d writes, and these rows are new: %v", why, total, changed)
		}
	}
	x.now = x.now.Add(15 * time.Minute)
	quiet("the same page")
	for i := range posts {
		posts[i].Grabs, posts[i].Seeders = 7+i, 3
	}
	x.now = x.now.Add(15 * time.Minute)
	quiet("only fetched more often")
	posts[1].Size++
	x.now = x.now.Add(15 * time.Minute)
	if changed, _ := poll(); len(changed) != 2 {
		t.Errorf("one copy is another one now, and these rows are new: %v", changed)
	}
	// A source can say later when a copy was posted.
	posts[1].UsenetDate = x.now.Add(-26 * time.Hour)
	x.now = x.now.Add(time.Minute)
	if changed, _ := poll(); len(changed) != 2 {
		t.Errorf("one copy has its posting time now, and these rows are new: %v", changed)
	}
	quiet("the posting time again")
	x.now = x.now.Add(time.Hour)
	if changed, _ := poll(); len(changed) != 22+4 {
		t.Errorf("after an hour %d rows get their new time, want all 26", len(changed))
	}
	var oldest, newest, firstSeen int64
	if err := x.s.db.QueryRowContext(t.Context(), `SELECT MIN(last_seen),MAX(last_seen),MAX(first_seen) FROM availability_releases`).Scan(&oldest, &newest, &firstSeen); err != nil || oldest != x.now.Unix() || newest != oldest || firstSeen != began.Unix() {
		t.Errorf("first seen %d, last seen %d to %d, want %d and %d: %v", firstSeen, oldest, newest, began.Unix(), x.now.Unix(), err)
	}
}

// Somebody waits while a search's copies are noted. Those that are stored already are
// read together, however many there are.
func TestASearchReadsItsStoredCopiesTogether(t *testing.T) {
	x := setup(t)
	title := x.cat.titles[core.MovieKey(1)]
	asked := func(rs []core.Release) int64 {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		if err := x.s.RecordSearch(ctx, &title, rs); err != nil {
			t.Fatal(err)
		}
		return stats.Queries()
	}
	var many []core.Release
	for i := range 150 {
		many = append(many, x.release(fmt.Sprint("copy", i)))
	}
	asked(many)
	var stored int
	if err := x.s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM availability_releases`).Scan(&stored); err != nil || stored != len(many) {
		t.Fatalf("%d copies are stored, want %d: %v", stored, len(many), err)
	}
	few, all := asked(many[:10]), asked(many)
	if all > few {
		t.Errorf("10 stored copies take %d statements, 150 take %d", few, all)
	}
}
