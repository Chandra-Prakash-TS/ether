package catalog

import (
	"cmp"
	"context"
	"database/sql/driver"
	"encoding/binary"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

// On SQLite the index of people's names says which people have a word, and
// nothing that ranks them: for "love" the rows of ten thousand people were
// fetched, one by one, to keep a few. So the number of credits of each person is
// in memory, some six bytes each, and only the rows of the first few are read.
// The numbers only choose; what is shown and ranked is read from the rows.

// personCredits is every person with a credit, by id, with their number.
type personCredits struct {
	ids     []uint32
	credits []uint16
	read    time.Time
}

type personCreditCache struct {
	loaded  atomic.Pointer[personCredits]
	used    atomic.Int64
	loading sync.Mutex
}

// personCreditsEvery is how old the numbers may get. A person added since has
// none and stands behind the others until then.
const personCreditsEvery = 12 * time.Hour

func (p *personCredits) of(id int64) uint16 {
	if at, ok := slices.BinarySearch(p.ids, uint32(id)); ok {
		return p.credits[at]
	}
	return 0
}

// personCreditCounts returns the numbers, or nil while they are read for the
// first time behind a server. In memory (tests and tools) they are read anew.
func (c *Catalog) personCreditCounts(ctx context.Context) (*personCredits, error) {
	cache := &c.personCounts
	cache.used.Store(time.Now().UnixNano())
	if !c.searchFile.onDisk {
		return c.readPersonCredits(ctx)
	}
	p := cache.loaded.Load()
	if p != nil && time.Since(p.read) < personCreditsEvery || !cache.loading.TryLock() {
		return p, nil
	}
	if !c.beginBackground() {
		cache.loading.Unlock()
		return p, nil
	}
	go func() {
		defer c.background.Done()
		defer cache.loading.Unlock()
		ctx, cancel := c.publicationLifecycleContext(ctx)
		defer cancel()
		fresh, err := c.readPersonCredits(store.WithBackgroundDB(ctx))
		if err != nil {
			if ctx.Err() == nil {
				c.log.Warn("search: could not read how many credits people have", "err", err)
			}
			return
		}
		cache.loaded.Store(fresh)
	}()
	return p, nil
}

func (c *Catalog) readPersonCredits(ctx context.Context) (*personCredits, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT person_tmdb,MIN(credits,65535) FROM catalog_person_names`+c.indexedBy("catalog_person_names_credits")+` WHERE credits>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type person struct {
		id      uint32
		credits uint16
	}
	var all []person
	for rows.Next() {
		var id int64
		var credits uint16
		if err := rows.Scan(&id, &credits); err != nil {
			return nil, err
		}
		if id > 0 && id < 1<<32 {
			all = append(all, person{uint32(id), credits})
		}
	}
	slices.SortFunc(all, func(a, b person) int { return cmp.Compare(a.id, b.id) })
	p := &personCredits{ids: make([]uint32, len(all)), credits: make([]uint16, len(all)), read: time.Now()}
	for i, one := range all {
		p.ids[i], p.credits[i] = one.id, one.credits
	}
	return p, rows.Err()
}

// rowIDs is the aggregate ether_row_ids(rowid): the ids of all rows as one blob.
type rowIDs struct{ out []byte }

func (r *rowIDs) Step(_ *sqlite.FunctionContext, args []driver.Value) error {
	id, _ := args[0].(int64)
	r.out = binary.LittleEndian.AppendUint64(r.out, uint64(id))
	return nil
}
func (r *rowIDs) WindowInverse(*sqlite.FunctionContext, []driver.Value) error { return nil }
func (r *rowIDs) WindowValue(*sqlite.FunctionContext) (driver.Value, error)   { return r.out, nil }
func (r *rowIDs) Final(*sqlite.FunctionContext)                               {}

func init() {
	sqlite.MustRegisterFunction("ether_row_ids", &sqlite.FunctionImpl{NArgs: 1, Deterministic: true,
		MakeAggregate: func(sqlite.FunctionContext) (sqlite.AggregateFunction, error) { return &rowIDs{}, nil }})
}

// personCandidates returns the ids of up to limit people that have the words of
// terms, those with the most credits, and of as many that have words which begin with
// them.
func (c *Catalog) personCandidates(ctx context.Context, terms namematch.Terms, counts *personCredits, limit int) ([]core.RatingKey, error) {
	var out []core.RatingKey
	for _, beginning := range []string{"*", ""} {
		var raw []byte
		db := c.metadataReader(ctx)
		if err := db.QueryRowContext(ctx, `SELECT ether_row_ids(rowid) FROM catalog_person_names_fts WHERE catalog_person_names_fts MATCH ?`,
			personPrefixExpression(terms, `"`, beginning, " ", " OR ")).Scan(&raw); err != nil {
			return nil, err
		}
		type person struct {
			id      int64
			credits uint16
		}
		people := make([]person, 0, len(raw)/8)
		for i := 0; i+8 <= len(raw); i += 8 {
			id := int64(binary.LittleEndian.Uint64(raw[i:]))
			people = append(people, person{id, counts.of(id)})
		}
		slices.SortFunc(people, func(a, b person) int {
			return cmp.Or(cmp.Compare(b.credits, a.credits), cmp.Compare(a.id, b.id))
		})
		for _, one := range people[:min(len(people), limit)] {
			if key := core.RatingKey(one.id); !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
		if len(people) <= limit {
			// Those with the whole words are among them.
			break
		}
	}
	return out, nil
}

// sqlitePeopleSQL reads the people of that name written together, and the
// candidates.
func (c *Catalog) sqlitePeopleSQL(ctx context.Context, terms namematch.Terms, limit int) (string, []any, error) {
	exact := `SELECT person_tmdb,name,credits FROM catalog_person_names WHERE ` + sqlitePersonJoined + `=? AND credits>0
		ORDER BY credits DESC, person_tmdb LIMIT ?`
	counts, err := c.personCreditCounts(ctx)
	if err != nil {
		return "", nil, err
	}
	if counts == nil {
		// Just after the start: any people with the words, which costs no more.
		prefix, args := c.personPrefixSQL(terms, limit)
		return `SELECT * FROM (` + exact + `) AS exact_names UNION ALL SELECT * FROM (` + prefix + `) AS prefix_names`, append([]any{terms.Joined, limit}, args...), nil
	}
	ids, err := c.personCandidates(ctx, terms, counts, limit)
	if err != nil {
		return "", nil, err
	}
	in, args := c.keyMembership("person_tmdb", false, ids)
	return strings.Join([]string{`SELECT * FROM (`, exact, `) AS exact_names UNION ALL SELECT person_tmdb,name,credits FROM catalog_person_names WHERE credits>0 AND `, in}, ""),
		append([]any{terms.Joined, limit}, args...), nil
}
