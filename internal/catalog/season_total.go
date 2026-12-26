package catalog

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// seriesWithEpisodes selects the series that have a stored episode of any kind, and
// maybe some more: those catalog_show_episodes counts (it leaves out episodes without
// a date and adult ones), and the few others. ok is false while an update still builds
// the indexes these are found by.
func (c *Catalog) seriesWithEpisodes() (query string, ok bool) {
	undated, adult := c.indexedBy(titleReleasedIndex), c.indexedBy("catalog_plex_cover_sort_title_asc")
	return "SELECT show_key FROM catalog_show_episodes" +
		" UNION ALL SELECT show_key FROM catalog_titles" + undated + "WHERE type='episode' AND released_ts=0" +
		" UNION ALL SELECT show_key FROM catalog_titles" + adult + "WHERE type='episode' AND adult>0" +
		" UNION ALL SELECT show_key FROM catalog_titles" + adult + "WHERE type='episode' AND adult<0", undated != "" && adult != ""
}

// asksOnlyOf reports whether none of the conditions names a column of alias.
func asksOnlyOf(alias string, conds ...string) bool {
	column := regexp.MustCompile(`\b` + alias + `\.`)
	return !slices.ContainsFunc(conds, column.MatchString)
}

// seasonTotalSQL counts the seasons of storedSeasonRules by series. Asked season by
// season, the total of a large library asks each series again for each of its seasons,
// and looks twice for episodes of a season though most series have none stored. ok is
// false for a question that has to be asked season by season.
func (c *Catalog) seasonTotalSQL(ctx context.Context, f core.Filter) (query string, args []any, ok bool, err error) {
	if store.DialectOf(c.db) != store.SQLite || f.IncludeKeys != nil || f.SearchVisibility || ownedLibrarySource(f) {
		return "", nil, false, nil
	}
	series, ok := c.seriesWithEpisodes()
	if !ok {
		return "", nil, false, nil
	}
	rules, err := c.storedSeasonRules(ctx, f, false)
	if err != nil {
		return "", nil, false, err
	}
	at := slices.Index(rules.own, rules.listable)
	if at < 0 || !asksOnlyOf("s", rules.show) || !asksOnlyOf("t", rules.own...) {
		return "", nil, false, nil
	}
	own := slices.Clone(rules.own)
	own[at] = "(CASE WHEN s.show_key IN (" + series + ") THEN " + rules.listable + " ELSE " + rules.listableAlone + " END)"
	query = "WITH seasons AS MATERIALIZED (SELECT s.show_key AS show_key, COUNT(*) AS n FROM catalog_titles s NOT INDEXED WHERE s.key>? AND s.key<? AND " +
		strings.Join(own, " AND ") + " GROUP BY s.show_key)" +
		" SELECT COALESCE(SUM(seasons.n),0) FROM seasons CROSS JOIN catalog_titles t NOT INDEXED ON t.key=seasons.show_key WHERE " + forManyTitles(rules.show)
	args = append(append([]any{seasonKeyStart, seasonKeyEnd}, rules.ownArgs...), rules.showArgs...)
	return query, args, true, nil
}

// keptUnderLabels adds to key, where labels decide about f, the generation of what
// labels are read from: owners change those without a write to the catalogue. epoch is
// 0 where none do. ok is false when a total can't be kept.
func (c *Catalog) keptUnderLabels(ctx context.Context, f core.Filter, key string) (named string, epoch int64, ok bool) {
	if !c.hasLiveCollectionLabels(f) {
		return key, 0, true
	}
	epoch, err := viewerpolicy.Read(ctx, c.metadataReader(ctx))
	if err != nil || epoch <= 0 {
		return key, 0, false
	}
	return key + "|labels:" + strconv.FormatInt(epoch, 10), epoch, true
}

// labelsUnchanged reports whether labels still read as they did under epoch.
func (c *Catalog) labelsUnchanged(ctx context.Context, epoch int64) bool {
	if epoch == 0 {
		return true
	}
	current, err := viewerpolicy.Read(ctx, c.metadataReader(ctx))
	return err == nil && current == epoch
}
