package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// The total of a search is exact: every title that matches and that the viewer
// may see. The file and the memory say what matches; what the viewer may see
// the database says, by the rules of the page.

// matchCount is the titles of a query that the viewer may see.
type matchCount struct {
	hits     []titleHit // in key order
	admitted titleSet
	m        *titleMatches
}

// name returns how well key's name answers the query, if it is counted.
func (n *matchCount) name(key core.RatingKey) (core.TitleNameRank, bool) {
	ord, ok := n.m.snapshot.Find(int64(key))
	if !ok || !n.admitted.has(ord) {
		return 0, false
	}
	at, ok := slices.BinarySearchFunc(n.hits, ord, func(hit titleHit, ord uint32) int { return int(hit.ord) - int(ord) })
	if !ok {
		return 0, false
	}
	return n.hits[at].name, true
}

// namedScore marks a title whose name answers the query (Named).
const namedScore = 1

// countMatches counts the titles of every arm, and those given beside them, into
// page.
func (c *Catalog) countMatches(ctx context.Context, m *titleMatches, given []core.TitleSearchKey, filters []core.Filter, policy string, policyArgs []any, page *core.CanonicalSearchPage) (*matchCount, error) {
	n := &matchCount{m: m}
	for _, arm := range m.arms {
		hits, err := m.hits(ctx, arm)
		if err != nil {
			return nil, err
		}
		// A name that begins so answers the query; one that has its words
		// somewhere does not, however popular the title is.
		score := 0
		if arm.tier <= matchNameStart {
			score = namedScore
		}
		for i := range hits {
			hits[i].score = score
		}
		n.hits = mergeHits(n.hits, hits)
	}
	var more []titleHit
	for _, row := range given {
		if ord, ok := m.snapshot.Find(int64(row.Key)); ok {
			more = append(more, titleHit{ord, namedScore, row.NameRank})
		}
	}
	slices.SortFunc(more, func(a, b titleHit) int { return int(a.ord) - int(b.ord) })
	n.hits = mergeHits(n.hits, more)
	if len(n.hits) == 0 {
		n.admitted = newTitleSet(m.snapshot.Len())
		return n, nil
	}
	var err error
	if n.admitted, err = c.plainMatches(ctx, m, n.hits, filters, policy, policyArgs); err != nil {
		return nil, err
	}
	if n.admitted == nil {
		if n.admitted, err = c.admittedMatches(ctx, m, n.hits, policy, policyArgs); err != nil {
			return nil, err
		}
	}
	for _, hit := range n.hits {
		if !n.admitted.has(hit.ord) {
			continue
		}
		page.Total++
		page.Named = page.Named || hit.name > UnmatchedTitleName || hit.score == namedScore
		if hit.name == ExactTitleName {
			page.ExactTitlePrefix++
		}
	}
	return n, nil
}

// admittedMatches asks the database about every title found.
func (c *Catalog) admittedMatches(ctx context.Context, m *titleMatches, hits []titleHit, policy string, policyArgs []any) (titleSet, error) {
	set := newTitleSet(m.snapshot.Len())
	ords := make([]uint32, len(hits))
	for i, hit := range hits {
		ords[i] = hit.ord
	}
	return set, c.judgeMatches(ctx, m, ords, policy, policyArgs, set.add)
}

// minPlainMatches is how many titles a query must find before the exceptions
// are read instead of every title found. The exceptions of a library are a few
// thousand titles.
const minPlainMatches = 200

// plainMatches is what a viewer without limits may see of hits: every dated
// title, but for the exceptions, which the database judges. It returns nil
// where the exceptions cannot be told.
func (c *Catalog) plainMatches(ctx context.Context, m *titleMatches, hits []titleHit, filters []core.Filter, policy string, policyArgs []any) (titleSet, error) {
	if len(hits) < minPlainMatches || policy == "" {
		return nil, nil
	}
	types, exceptions, exceptionArgs, ok := c.searchExceptions(ctx, filters)
	if !ok {
		return nil, nil
	}
	var kinds searchfile.Kind
	for _, typ := range types {
		kinds |= searchKinds[string(typ)]
	}
	set := newTitleSet(m.snapshot.Len())
	for _, hit := range hits {
		if m.snapshot.Kind(hit.ord)&kinds != 0 {
			set.add(hit.ord)
		}
	}
	var ask []uint32
	db := c.metadataReader(ctx)
	if err := c.readMatchKeys(ctx, m, store.PlanOnce(db, "SELECT DISTINCT key FROM ("+exceptions+") exceptions"), exceptionArgs, func(ord uint32) {
		if set.has(ord) {
			set.remove(ord)
			ask = append(ask, ord)
		}
	}); err != nil {
		return nil, err
	}
	return set, c.judgeMatches(ctx, m, ask, policy, policyArgs, set.add)
}

// searchExceptions is U: the films and shows, of the types in filters, for
// which a dated title of the catalogue isn't simply in scope. Every other
// dated title passes one of the filters. ok is false where that can't be told.
//
// It rests on the browse total's own rule (tallyShape, tallyUnsettled). A
// search differs from a browse in that a title needn't be in the mirror, and
// that an undated one can be in scope; those are all in U. An adult title and
// one with another identity are in no word's list.
func (c *Catalog) searchExceptions(ctx context.Context, filters []core.Filter) (types []core.MediaType, keys string, args []any, ok bool) {
	if core.CatalogViewerRestricted(ctx) {
		return nil, "", nil, false
	}
	release, _ := c.searchRootReleaseSQL("t")
	if c.orPlaybackPin(ctx, "t", release) != release {
		return nil, "", nil, false
	}
	var arms []string
	plain := map[core.MediaType]bool{}
	for _, f := range filters {
		if f.Type != core.TypeMovie && f.Type != core.TypeShow {
			return nil, "", nil, false
		}
		if !slices.Contains(types, f.Type) {
			types = append(types, f.Type)
		}
		if plain[f.Type] {
			// Filters of one type add to each other.
			continue
		}
		if f.Type == core.TypeMovie && c.config().ReleaseMode == config.ModeDigital {
			continue
		}
		f = c.viewerPaging(ctx, f)
		if !f.CatalogCandidates {
			if policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, true); policy != nil {
				if hidden, _ := policy.ForDialect(store.DialectOf(c.db)).SQLHidden(); hidden != "0=1" {
					continue
				}
			}
			f.CatalogCandidates = true
		}
		shape, whole := c.tallyShape(f)
		if !whole || shape.genre != "" || shape.country != "" || shape.studioNames != "" || shape.years || shape.yearSet != nil ||
			shape.first != nil || shape.ranked {
			continue
		}
		// The titles in memory know nothing of the tally's own bookkeeping.
		shape.pending, shape.staged, shape.unaired = false, false, false
		unsettled, unsettledArgs := c.tallyUnsettled(shape, f)
		arms, args = append(arms, unsettled), append(args, unsettledArgs...)
		plain[f.Type] = true
	}
	for _, typ := range types {
		if !plain[typ] {
			return nil, "", nil, false
		}
		arms, args = append(arms, "SELECT key FROM catalog_titles WHERE type=? AND released_ts=0"), append(args, string(typ))
	}
	return types, strings.Join(arms, " UNION ALL "), args, len(types) > 0
}

// countOthers counts what a search shows beside the titles found by name: films
// and shows by the people in them, which count once with the titles found by
// name, and plugin items. sql names the eligible rows ("WITH ... eligible AS").
func (c *Catalog) countOthers(ctx context.Context, n *matchCount, sql string, args []any, page *core.CanonicalSearchPage) (credited map[core.RatingKey]bool, err error) {
	keys := "json_group_array(r.key)"
	if store.DialectOf(c.db) == store.Postgres {
		keys = "CAST(json_agg(r.key) AS TEXT)"
	}
	const isCredit = "r.eligible_credit_score IS NOT NULL"
	statement := sql + "SELECT COUNT(CASE WHEN NOT (" + isCredit + ") THEN 1 END),COUNT(CASE WHEN r.name_rank=? THEN 1 END)," +
		"CASE WHEN COUNT(CASE WHEN r.name_rank>0 OR r.native_score>=0.83 OR r.eligible_credit_score>=0.83 THEN 1 END)>0 THEN 1 ELSE 0 END," +
		"COALESCE(" + keys + " FILTER (WHERE " + isCredit + "),'[]') FROM eligible r"
	db := c.metadataReader(ctx)
	var others, exact, named int
	var raw []byte
	if err := store.ScanReadWithoutJIT(ctx, db, store.PlanOnce(db, statement), append(args, int(ExactTitleName)), &others, &exact, &named, &raw); err != nil {
		return nil, err
	}
	var found []core.RatingKey
	if err := json.Unmarshal(raw, &found); err != nil {
		return nil, fmt.Errorf("titles by their people: %w", err)
	}
	credited = make(map[core.RatingKey]bool, len(found))
	for _, key := range found {
		if credited[key] {
			continue
		}
		credited[key] = true
		if _, counted := n.name(key); !counted {
			others++
		}
	}
	page.Total += others
	page.ExactTitlePrefix += exact
	page.Named = page.Named || named != 0
	return credited, nil
}
