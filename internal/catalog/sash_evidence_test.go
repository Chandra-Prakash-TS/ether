package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// BenchmarkSashSeasonsLargeLibrary models a 60-show page of a 38,600-show
// library. The fixture and index analysis stay outside the timing loop.
func BenchmarkSashSeasonsLargeLibrary(b *testing.B) {
	db := store.OpenTest(b)
	c := &Catalog{db: db}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	_, err := db.ExecContext(b.Context(), `WITH RECURSIVE shows(n) AS (
		SELECT 1 UNION ALL SELECT n+1 FROM shows WHERE n<38600
	), episodes(n) AS (
		SELECT 1 UNION ALL SELECT n+1 FROM episodes WHERE n<12
	)
	INSERT INTO catalog_titles(key,type,show_key,season,episode,released_ts,release_known,child_count)
	SELECT CAST(? AS BIGINT)+n,'show',0,0,0,?,1,1 FROM shows
	UNION ALL SELECT CAST(? AS BIGINT)+n*10000,'season',CAST(? AS BIGINT)+n,1,0,?,1,12 FROM shows
	UNION ALL SELECT CAST(? AS BIGINT)+CAST(s.n AS BIGINT)*10000000+e.n,'episode',CAST(? AS BIGINT)+s.n,1,e.n,?,1,0
	FROM shows s CROSS JOIN episodes e`,
		core.ShowKey(0), now.Unix(), core.SeasonKey(0, 1), core.ShowKey(0), now.Unix(),
		core.EpisodeKey(0, 1, 0), core.ShowKey(0), now.Unix())
	if err != nil {
		b.Fatal(err)
	}
	if _, err := db.ExecContext(b.Context(), "ANALYZE"); err != nil {
		b.Fatal(err)
	}
	page := make([]core.RatingKey, 60)
	for i := range page {
		page[i] = core.ShowKey(int64(1 + i*650))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := c.SashSeasons(b.Context(), page, now)
		if err != nil || len(got) != len(page) || len(got[page[0]]) != 1 || got[page[0]][0].Aired != 12 {
			b.Fatalf("schedules: %d shows, first = %+v, error = %v", len(got), got[page[0]], err)
		}
	}
}
