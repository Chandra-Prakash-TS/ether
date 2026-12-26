package catalog

import (
	"context"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// highestRatingRank is the highest content_rating_rank (ratingScaleV3Drift).
const highestRatingRank = 6

const ratingOrder = "catalog_titles_rating_order_asc"

func init() {
	// Both directions put rank zero last and use an ascending key for ties.
	// The public per-type index fixes all three visibility columns. Stored
	// children and owned sources can mix browsable and unbrowsable rows.
	store.Register("catalog", 97, `
CREATE INDEX catalog_browse_rating_order_asc ON catalog_titles(type, browsable, adult, (content_rating_rank = 0), content_rating_rank ASC, key);
CREATE INDEX catalog_browse_rating_order_desc ON catalog_titles(type, browsable, adult, (content_rating_rank = 0), content_rating_rank DESC, key);
CREATE INDEX catalog_titles_rating_order_asc ON catalog_titles(type, adult, (content_rating_rank = 0), content_rating_rank ASC, key);
CREATE INDEX catalog_titles_rating_order_desc ON catalog_titles(type, adult, (content_rating_rank = 0), content_rating_rank DESC, key);
CREATE INDEX catalog_root_rating_order_asc ON catalog_titles(adult, (content_rating_rank = 0), content_rating_rank ASC, key) WHERE type IN ('movie','show');
CREATE INDEX catalog_root_rating_order_desc ON catalog_titles(adult, (content_rating_rank = 0), content_rating_rank DESC, key) WHERE type IN ('movie','show');
`)
}

func ratingOrderIndex(prefix string, desc bool) string {
	if desc {
		return prefix + "_desc"
	}
	return prefix + "_asc"
}

func contentRatingOrder(alias string, desc bool) string {
	column := alias + ".content_rating_rank"
	direction := " ASC"
	if desc {
		direction = " DESC"
	}
	return "(" + column + " = 0) ASC, " + column + direction
}

// strictestFirstPage reads a page of one type by age rating, the strictest first, those
// without one last and equal ones by key: the index has the mildest first and the key
// after it.
func (c *Catalog) strictestFirstPage(ctx context.Context, alias, where string, args []any, offset, limit int) ([]core.Title, error) {
	return c.pageOfRatings(ctx, alias, ratingOrder, true, where, args, nil, offset, limit)
}

// ratedTitle is where a page ended.
type ratedTitle struct {
	rank int64
	key  core.RatingKey
}

// pageOfRatings reads a page in the order of contentRatingOrder, level by level
// (pageOfGroups), from the first title behind after.
func (c *Catalog) pageOfRatings(ctx context.Context, alias, index string, desc bool, where string, args []any, after *ratedTitle, offset, limit int) ([]core.Title, error) {
	rank := alias + ".content_rating_rank"
	var ranks []int64
	for level := int64(1); level <= highestRatingRank; level++ {
		ranks = append(ranks, level)
	}
	if desc {
		slices.Reverse(ranks)
	}
	ranks = append(ranks, 0)
	if after != nil {
		ranks = ranks[max(0, slices.Index(ranks, after.rank)):]
	}
	groups := make([]pageGroup, len(ranks))
	for i, level := range ranks {
		groups[i] = pageGroup{fmt.Sprintf("%s AND %s=%d", c.valueIs(rank+" = 0", level == 0), rank, level), alias + ".key"}
	}
	if after != nil {
		groups[0].where += fmt.Sprintf(" AND %s.key>%d", alias, int64(after.key))
	}
	return c.pageOfGroups(ctx, "catalog_titles "+alias+c.indexedBy(index), alias+".key", where, args, groups, offset, limit)
}
