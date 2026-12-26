package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

// readAheadFrom is how many members make a list a large one. A smaller one is saved in a
// moment however slow the disk is.
const readAheadFrom = 50

// titlesOfList is what a save reads of every title of the list: when it was released, and
// when it could first be seen at home or was first broadcast.
var titlesOfList = []string{
	`SELECT SUM(t.content_rating_rank+t.browsable+t.release_known+t.released_ts+t.adult+t.year+t.popularity+t.rating)
		FROM json_each(?) k CROSS JOIN catalog_titles t ON t.key=k.value`,
	`SELECT SUM(h.checked+h.earliest_ts) FROM json_each(?) k CROSS JOIN catalog_home_release h ON h.key=k.value`,
	`SELECT SUM(a.aired_at) FROM json_each(?) k CROSS JOIN catalog_show_aired a ON a.key=k.value`,
}

// readAhead reads what saving keys as the list id will read, before the save begins. A list
// is saved in one piece, so that nobody ever sees half of it. With some thousand titles on a
// slow disk that took half a minute, nearly all of it to read what depends on each title,
// and nobody could save anything meanwhile. SQLite has one writer at a time, PostgreSQL has
// many.
func (s *Service) readAhead(ctx context.Context, id int64, keys []core.RatingKey, unshared map[core.RatingKey]bool, sortKeys map[core.RatingKey]string) {
	if store.DialectOf(s.db) != store.SQLite {
		return
	}
	old, err := readMemberRows(ctx, s.db, id)
	if err != nil || max(len(old), len(keys)) < readAheadFrom {
		return // the save says what is wrong
	}
	plan := planMembers(old, keys, unshared, sortKeys)
	at := make(map[int64]core.RatingKey, len(old))
	for _, row := range old {
		at[row.pos] = row.key
	}
	titles := append([]core.RatingKey(nil), keys...)
	var changed, series []core.RatingKey
	for _, pos := range plan.deletes {
		if !plan.moving[pos] {
			titles = append(titles, at[pos])
		}
		changed = append(changed, at[pos])
	}
	for _, row := range plan.upserts {
		changed = append(changed, row.key)
	}
	for _, key := range changed {
		if key.Kind() != core.KindMovie && !key.IsPluginKey() {
			series = append(series, key)
		}
	}
	for _, query := range titlesOfList {
		store.ReadPages(ctx, s.db, query, titles)
	}
	store.ReadPages(ctx, s.db, `SELECT COUNT(*) FROM json_each(?) k CROSS JOIN collections_members m INDEXED BY collections_members_title ON m.key=k.value`, changed)
	networkindex.ReadAhead(ctx, s.db, series)
}
