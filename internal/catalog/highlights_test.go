package catalog

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHighlightsComeFromWhatIsStored(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	client := &chartClient{}
	client.fail.Store(true)
	c, err := New(db, client, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	film, show := core.MovieKey(7), core.ShowKey(8)
	titles := []core.Title{
		{Key: film, Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: 7}},
		{Key: show, Type: core.TypeShow, Title: "Show", IDs: core.IDs{TMDB: 8}},
	}
	if err := c.upsertSummaries(ctx, titles, true); err != nil {
		t.Fatal(err)
	}
	for _, cr := range []struct {
		key        core.RatingKey
		person     int
		name       string
		role, kind string
		ord        int
	}{
		{film, 1, "Second Director", "Director", "director", 1},
		{film, 2, "First Director", "Director", "director", 0},
		{film, 3, "A Writer", "Creator", "crew", 0},
		{show, 4, "A Producer", "Producer", "crew", 0},
		{show, 5, "The Creator", "Creator", "crew", 1},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord) VALUES(?,?,?,?,?,?)`, int64(cr.key), cr.person, cr.name, cr.role, cr.kind, cr.ord); err != nil {
			t.Fatal(err)
		}
	}
	makers, err := c.LeadMakers(ctx, []core.RatingKey{film, show, core.MovieKey(9)})
	if err != nil || len(makers) != 2 || makers[film] != "First Director" || makers[show] != "The Creator" {
		t.Fatalf("makers = %v, %v", makers, err)
	}

	chart := func(typ string, at time.Time, items ...core.Title) {
		raw, _ := json.Marshal(items)
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_trends(name,media_type,items,fetched_at) VALUES('trending_day',?,?,?)`, typ, string(raw), at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	chart("movie", now.Add(-time.Hour), core.Title{Key: core.MovieKey(1)}, titles[0])
	chart("show", now.Add(-72*time.Hour), titles[1])
	ranks := c.TrendRanks(ctx)
	if ranks[film] != 2 || ranks[show] != 0 {
		t.Fatalf("ranks = %v: the film is second today, the shows' chart is three days old", ranks)
	}
}
