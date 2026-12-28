package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// SashSeasons reads dates and episode counts from the mirror, with one query
// for the page. A season announcement may exist before its episode rows do.
func (c *Catalog) SashSeasons(ctx context.Context, shows []core.RatingKey, now time.Time) (map[core.RatingKey][]core.SashSeason, error) {
	out := make(map[core.RatingKey][]core.SashSeason, len(shows))
	if len(shows) == 0 {
		return out, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `WITH wanted(key) AS (`+jsonIntegerRows(c.db)+`),
		children AS (
			SELECT t.show_key, t.type, t.season, t.episode, t.child_count,
				CASE WHEN t.release_known=1 AND t.released_ts<>0 THEN t.released_ts END AS air
			FROM wanted w JOIN catalog_titles t ON t.show_key=w.key
			WHERE t.season>0 AND t.adult=0 AND (t.type='season' OR (t.type='episode' AND t.episode>0))
		)
		SELECT show_key, season, COALESCE(MAX(CASE WHEN type='season' THEN child_count END),0),
			COUNT(DISTINCT CASE WHEN type='episode' THEN episode END),
			COALESCE(MIN(CASE WHEN type='episode' THEN episode END),0),
			COALESCE(MAX(CASE WHEN type='episode' THEN episode END),0),
			COUNT(DISTINCT CASE WHEN type='episode' AND air<=? THEN episode END),
			COALESCE(MIN(CASE WHEN type='episode' AND episode=1 THEN air END),MIN(CASE WHEN type='season' THEN air END),0),
			COALESCE(MAX(CASE WHEN type='episode' AND air<=? THEN air END),0),
			COALESCE(MIN(CASE WHEN type='episode' AND air>? THEN air END),0),
			COALESCE(MAX(CASE WHEN type='episode' AND episode>1 AND air<=? THEN air END),0),
			COALESCE(MIN(CASE WHEN type='episode' AND episode>1 AND air>? THEN air END),0)
		FROM children GROUP BY show_key, season ORDER BY show_key, season`,
		ratingKeyJSON(shows), now.Unix(), now.Unix(), now.Unix(), now.Unix(), now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var s core.SashSeason
		var premiere, last, next, lastOther, nextOther int64
		if err := rows.Scan(&key, &s.Number, &s.Expected, &s.Episodes, &s.FirstNumber, &s.LastNumber,
			&s.Aired, &premiere, &last, &next, &lastOther, &nextOther); err != nil {
			return nil, err
		}
		s.Premiere, s.LastAired, s.Next = sashDate(premiere), sashDate(last), sashDate(next)
		s.LastNonPremiere, s.NextNonPremiere = sashDate(lastOther), sashDate(nextOther)
		out[key] = append(out[key], s)
	}
	return out, rows.Err()
}

// SashHomeReleases preserves the type of each date. A combined home date or
// a verified local copy cannot tell us how a film was released.
func (c *Catalog) SashHomeReleases(ctx context.Context, movies []core.RatingKey) (map[core.RatingKey]core.SashHomeDates, error) {
	out := make(map[core.RatingKey]core.SashHomeDates, len(movies))
	if len(movies) == 0 {
		return out, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `WITH wanted(key) AS (`+jsonIntegerRows(c.db)+`)
		SELECT d.key, d.kind, MIN(d.released_ts)
		FROM wanted w JOIN catalog_home_release_dates d ON d.key=w.key
		WHERE d.kind IN (4,5,6) GROUP BY d.key,d.kind`, ratingKeyJSON(movies))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var kind int
		var ts int64
		if err := rows.Scan(&key, &kind, &ts); err != nil {
			return nil, err
		}
		d := out[key]
		switch kind {
		case 4:
			d.Digital = sashDate(ts)
		case 5:
			d.Physical = sashDate(ts)
		case 6:
			d.TV = sashDate(ts)
		}
		out[key] = d
	}
	return out, rows.Err()
}

// FirstBilled returns the first stored cast credit for each title on a page.
// Conflicting first credits leave the billing unknown.
func (c *Catalog) FirstBilled(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	out := make(map[core.RatingKey]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	query := keyedTitleRows(c.db, "t.key, cr.name",
		" JOIN catalog_credits cr ON cr.key=t.key AND cr.kind='cast' AND cr.ord=0", "")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var name string
		if err := rows.Scan(&key, &name); err != nil {
			return out, err
		}
		if previous, exists := out[key]; exists && previous != name {
			name = ""
		}
		out[key] = name
	}
	return out, rows.Err()
}

func sashDate(ts int64) time.Time {
	if ts == 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0).UTC()
}
