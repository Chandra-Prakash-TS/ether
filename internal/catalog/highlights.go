package catalog

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// trendRankMaxAge is how old the day's chart may be to be called today's.
	trendRankMaxAge = 36 * time.Hour
	// trendRankMemo is how long the ranks are kept in memory.
	trendRankMemo = time.Minute
	trendRanks    = 40
)

type trendRankMap struct {
	ranks map[core.RatingKey]int
	until time.Time
}

// TrendRanks returns the places 1 to 40 of today's stored charts, films and
// shows apart. It waits for no provider. Where nothing else on the server
// keeps the charts, it has them fetched in the background, once a day.
func (c *Catalog) TrendRanks(ctx context.Context) map[core.RatingKey]int {
	if !c.TMDBConfigured() {
		return nil
	}
	c.trendRankMu.Lock()
	defer c.trendRankMu.Unlock()
	now := c.now()
	if now.Before(c.trendRank.until) {
		return c.trendRank.ranks
	}
	const name = "trending_day"
	ranks := make(map[core.RatingKey]int, 2*trendRanks)
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		var raw string
		var fetched int64
		_ = c.db.QueryRowContext(ctx, `SELECT items,fetched_at FROM catalog_trends WHERE name=? AND media_type=?`, name, string(typ)).Scan(&raw, &fetched)
		age := now.Sub(time.Unix(fetched, 0))
		if key := "chart:" + name + ":" + string(typ); age > 24*time.Hour && !c.refreshMissed(key) {
			_, _ = c.hydrateValue(core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget)), key, 0, func(ctx context.Context) (any, error) {
				return c.refreshTrend(ctx, name, typ)
			})
		}
		var items []struct {
			Key core.RatingKey `json:"key"`
		}
		if age > trendRankMaxAge || json.Unmarshal([]byte(raw), &items) != nil {
			continue
		}
		for i, item := range items[:min(len(items), trendRanks)] {
			ranks[item.Key] = i + 1
		}
	}
	c.trendRank = trendRankMap{ranks: ranks, until: now.Add(trendRankMemo)}
	return ranks
}

// LeadMakers returns the first director of each film and the first creator of
// each show that has its credits stored.
func (c *Catalog) LeadMakers(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	out := make(map[core.RatingKey]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	query := keyedTitleRows(c.db, "t.key, cr.name, cr.ord, cr.person_tmdb",
		" JOIN catalog_credits cr ON cr.key=t.key AND (t.type='movie' AND cr.kind='director' OR t.type='show' AND cr.kind='crew' AND cr.role='Creator')", "")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type place struct{ ord, person int64 }
	first := make(map[core.RatingKey]place, len(keys))
	for rows.Next() {
		var key core.RatingKey
		var name string
		var at place
		if err := rows.Scan(&key, &name, &at.ord, &at.person); err != nil {
			return nil, err
		}
		if best, ok := first[key]; !ok || at.ord < best.ord || at.ord == best.ord && at.person < best.person {
			first[key], out[key] = at, name
		}
	}
	return out, rows.Err()
}
