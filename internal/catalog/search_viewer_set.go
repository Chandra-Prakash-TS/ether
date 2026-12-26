package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer with limits who types "the" finds half a million titles, and the
// database has to say of each whether they may see it. Asked one by one that
// takes seconds at every key they press. Read in key order it takes a fraction,
// and the answer does not depend on the word: so for a common word every title
// is judged once, by the same policy, and the answer serves the next words too,
// as long as nothing has been written that could change it.

// viewerSets holds those answers.
type viewerSets struct {
	mu    sync.Mutex
	sets  map[string]*viewerSet
	order []string
}

type viewerSet struct {
	done chan struct{}
	set  titleSet
	err  error
}

const (
	// viewerSetsHeld is how many answers are kept, each a bit for every title.
	viewerSetsHeld = 16
	// viewerSetReaders read the titles side by side.
	viewerSetReaders = 4
	// viewerSetWait is how long a page waits for its exact total. After that it
	// says that there are more, and a later page or search has the number.
	viewerSetWait = 700 * time.Millisecond
)

// searchJudgeLimits say how the database is asked which titles a viewer may see.
// The answers are the same. Zero is the usual limit; only tests set another.
type searchJudgeLimits struct {
	// Up to oneByOne titles are asked by key, more by reading every title.
	oneByOne int
	// From plain titles on only the exceptions are asked. The exceptions of a
	// library are a few thousand titles.
	plain int
}

func (l searchJudgeLimits) keyed() int      { return cmp.Or(l.oneByOne, 4000) }
func (l searchJudgeLimits) exceptions() int { return cmp.Or(l.plain, 200) }

// errTotalLater: the total is still being counted.
var errTotalLater = errors.New("the total of this search is still being counted")

// viewerSetStamp is everything that the answer depends on: the policy itself,
// the clock to the minute, what has been written to the catalogue, and the
// revisions of what decides for viewers. ok is false where that cannot be told.
func (c *Catalog) viewerSetStamp(ctx context.Context, m *titleMatches, policy string, policyArgs []any) (string, bool) {
	viewer := core.CatalogViewerID(ctx)
	var generation, watched, listed int64
	if err := c.db.QueryRowContext(ctx, `SELECT generation,COALESCE((SELECT committed FROM state_watch_listing WHERE user_id=?),0),
		COALESCE((SELECT generation FROM watchlist_items_revision WHERE user_id=?),0) FROM viewer_policy_generation WHERE id=1`, viewer, viewer).Scan(&generation, &watched, &listed); err != nil {
		return "", false
	}
	now := c.now()
	args := make([]any, len(policyArgs))
	for i, arg := range policyArgs {
		if n, ok := arg.(int64); ok && n == now.Unix() {
			arg = "now"
		}
		args[i] = arg
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256([]byte(policy + "\x00" + string(raw)))
	return fmt.Sprintf("%s %d %d %d %d %d %d", hex.EncodeToString(sum[:]), m.snapshot.Names(), c.writeGen.Load(), generation, watched, listed, now.Unix()/60), true
}

// viewerTitles returns which of all titles policy admits. wait bounds how long
// the caller waits (0 as long as it can); the reading goes on behind it.
func (c *Catalog) viewerTitles(ctx context.Context, m *titleMatches, policy string, policyArgs []any, wait time.Duration) (titleSet, error) {
	stamp, ok := c.viewerSetStamp(ctx, m, policy, policyArgs)
	if !ok {
		return c.judgeEveryTitle(ctx, m, policy, policyArgs)
	}
	sets := &c.viewerSets
	sets.mu.Lock()
	set := sets.sets[stamp]
	if set == nil && c.beginBackground() {
		set = &viewerSet{done: make(chan struct{})}
		if sets.sets == nil {
			sets.sets = map[string]*viewerSet{}
		}
		if len(sets.order) >= viewerSetsHeld {
			delete(sets.sets, sets.order[0])
			sets.order = sets.order[1:]
		}
		sets.sets[stamp], sets.order = set, append(sets.order, stamp)
		go func() {
			defer c.background.Done()
			ctx, cancel := c.shutdownContext(ctx)
			defer cancel()
			set.set, set.err = c.judgeEveryTitle(ctx, m, policy, policyArgs)
			if set.err != nil {
				sets.mu.Lock()
				delete(sets.sets, stamp)
				sets.mu.Unlock()
			}
			close(set.done)
		}()
	}
	sets.mu.Unlock()
	if set == nil {
		return nil, context.Canceled
	}
	var late <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		late = timer.C
	}
	select {
	case <-set.done:
		return set.set, set.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-late:
		return nil, errTotalLater
	}
}

// judgeEveryTitle reads the titles in key order, a few parts side by side.
func (c *Catalog) judgeEveryTitle(ctx context.Context, m *titleMatches, policy string, policyArgs []any) (titleSet, error) {
	db := c.metadataReader(ctx)
	statement := store.PlanOnce(db, "SELECT t.key FROM catalog_titles t WHERE t.key>=? AND t.key<=? AND ("+policy+")")
	titles := m.snapshot.Len()
	parts := make([]titleSet, viewerSetReaders)
	errs := make([]error, viewerSetReaders)
	var all sync.WaitGroup
	for i := range parts {
		from, to := i*titles/viewerSetReaders, (i+1)*titles/viewerSetReaders-1
		if to < from {
			continue
		}
		all.Go(func() {
			parts[i] = newTitleSet(titles)
			errs[i] = c.readMatchKeys(ctx, m, statement, append([]any{m.snapshot.Key(uint32(from)), m.snapshot.Key(uint32(to))}, policyArgs...), parts[i].add)
		})
	}
	all.Wait()
	set := newTitleSet(titles)
	for _, part := range parts {
		for i, word := range part {
			set[i] |= word
		}
	}
	return set, errors.Join(errs...)
}
