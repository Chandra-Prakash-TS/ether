package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// episodesBySeries are the rules of storedEpisodeRules as a condition about an episode
// alone, for a question that reads the episodes of the whole library. Asked episode by
// episode, a series is asked again for each of its episodes, and the keywords of an
// episode without a rating are looked for word by word. Most episodes have nothing of
// their own but what catalog_show_episode_ratings groups them by, so each such group is
// asked once, and the few others as before. ok is false for other questions.
func (c *Catalog) episodesBySeries(ctx context.Context, f core.Filter) (rules childRules, ok bool, err error) {
	if store.DialectOf(c.db) != store.SQLite || f.EpisodeShowKey != 0 || f.IncludeKeys != nil || f.SearchVisibility || ownedLibrarySource(f) ||
		f.Group != nil && !unwatchedOnly(*f.Group) {
		return childRules{}, false, nil
	}
	if rules, err = c.storedEpisodeRules(ctx, f); err != nil {
		return childRules{}, false, err
	}
	if !asksOnlyOf("e", rules.series) || !asksOnlyOf("t", rules.own...) {
		return childRules{}, false, nil
	}
	rules.series = forManyTitles(rules.series)
	rules.own = append([]string{"e.key>? AND e.key<?"}, rules.own...)
	rules.ownArgs = append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, rules.ownArgs...)
	if rules.seen == "" {
		rules.show, rules.showArgs = "e.show_key IN (SELECT t.key FROM catalog_titles t WHERE "+rules.series+")", rules.seriesArgs
		return rules, true, nil
	}
	group, groupArgs := c.childVisibilityCondsOn(f.ChildVisibility, childCols{rating: "h.content_rating", rank: "h.rating_rank", collection: "h.collection_name"})
	grouped := "(e.show_key,e.content_rating,e.content_rating_rank,e.collection_name) IN (SELECT h.show_key,h.content_rating,h.rating_rank,h.collection_name FROM catalog_show_episode_ratings h" +
		c.episodeCountShowJoin("h") + " WHERE " + forManyTitles(allOf(group)) + " AND " + rules.series + ")"
	// The groups leave out episodes without a date; a playback can hold one of those.
	single, singleArgs := "(e.released_ts=0)", []any(nil)
	if own, args := c.episodesWithOwnFacts(f.ChildVisibility); own != "" {
		single, singleArgs = "(e.released_ts=0 OR e.key IN ("+own+"))", args
	}
	// Not a CASE: as a value, a list of several columns that lacks an episode is read to
	// its end for each such episode, in search of a NULL.
	rules.show = "(" + single + " AND " + c.storedEpisodeShowProbe(rules.series+" AND "+forManyTitles(rules.seen)) + " OR NOT " + single + " AND " + grouped + ")"
	rules.showArgs = slices.Concat(singleArgs, rules.seriesArgs, rules.seenArgs, singleArgs, groupArgs, rules.seriesArgs)
	return rules, true, nil
}

// episodePageBySeries reads a page of the total episodes, in the order given, that a walk
// one by one finds late: far down in the list, or for a viewer who may see few of them,
// whose series are then the place to start.
func (c *Catalog) episodePageBySeries(ctx context.Context, f core.Filter, order string, offset, limit, total int, few bool) (items []core.Title, ok bool, err error) {
	rules, ok, err := c.episodesBySeries(ctx, f)
	if err != nil || !ok {
		return nil, false, err
	}
	own := strings.Join(rules.own, " AND ")
	from, args := "catalog_titles e NOT INDEXED WHERE "+own+" AND "+rules.show, slices.Concat(rules.ownArgs, rules.showArgs)
	if children := c.indexedBy(titleChildrenIndex); few && children != "" {
		from = "(SELECT t.key FROM catalog_titles t WHERE " + rules.series + ") series CROSS JOIN catalog_titles e" + children + "WHERE e.show_key=series.key AND " + own
		args = slices.Concat(rules.seriesArgs, rules.ownArgs)
		if rules.seen != "" {
			from, args = from+" AND "+c.storedEpisodeShowProbe(rules.seen), append(args, rules.seenArgs...)
		}
	}
	return c.childPageFrom(ctx, "e", from, args, order, offset, limit, total)
}

// episodeOrder is how BrowseStoredEpisodes orders q, and the index a page near an end is
// walked in: front from the start, back from the end. "" stands for the order of the
// keys. Backwards an order is walked only when that doesn't sort many equal values.
func (c *Catalog) episodeOrder(ctx context.Context, q core.BrowseQuery) (order, index string, front, back bool) {
	scoped := storedShowScoped(q.Filter)
	switch {
	case len(q.SortTerms) != 0:
		sort := c.indexedBrowseSort(ctx, q, "e")
		return sort.order, sort.index, sort.index != "", sort.index != "" && !q.SortTerms[0].Desc
	case len(q.SecondarySorts) != 0:
	case q.Sort == core.SortKey || q.Sort == core.SortIndex:
		if q.Desc {
			return "e.key DESC", "", true, true
		}
		return "e.key ASC", "", true, true
	case q.Sort == "" || q.Sort == core.SortPopularity && !q.Desc:
		if scoped {
			return "e.show_key ASC, e.key ASC", "", true, false
		}
		return "e.key ASC", "", true, true
	case q.Sort == core.SortReleased:
		index = "catalog_episode_release_asc"
		order = "(e.released_ts=0) ASC, e.released_ts ASC, e.key DESC"
		if q.Desc {
			order = "(e.released_ts=0) ASC, e.released_ts DESC, e.key ASC"
		}
		return order, index, true, false
	}
	order = storedChildOrder("e", q) + browseKeyOrder("e", q)
	if len(q.SecondarySorts) == 0 {
		index = c.episodeOrderIndexName(q)
	}
	front = index != "" && c.indexedBy(index) != ""
	return order, index, front, front && (q.Sort == core.SortTitle && !q.Desc || q.Sort == core.SortAdded)
}

// lastEpisodes reads a page near the end of the total episodes by walking the order's
// index backwards. ok is false without the index.
func (c *Catalog) lastEpisodes(ctx context.Context, f core.Filter, index, order string, offset, limit, total int) (items []core.Title, ok bool, err error) {
	hint := " NOT INDEXED "
	if index != "" {
		hint = c.indexedBy(index)
	}
	if hint == "" {
		return nil, false, nil
	}
	where, args, err := c.storedEpisodesProbeWhere(ctx, f)
	if err != nil {
		return nil, false, err
	}
	args = append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, args...)
	return c.childPageFrom(ctx, "e", "catalog_titles e"+hint+"WHERE e.key>? AND e.key<? AND "+where, args, order, offset, limit, total)
}
