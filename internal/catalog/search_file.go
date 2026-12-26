package catalog

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// The search file (package searchfile) is filled from the catalogue once and
// then follows it: the journal of changed titles (title_changes.go) names the
// titles, and their names, year, kind and popularity are read again.
//
// Each server has a file of its own, on PostgreSQL too, and its own row among
// the journal's readers. The row's position is that of the numbers saved in the
// file, so the journal keeps whatever a server needs after a crash. Its name
// carries the day it was last seen (by the database's clock): a server that
// stays away for searchConsumerDays loses its row, the journal is cleared
// without it, and it fills a new file when it comes back.
const (
	searchConsumerPrefix = "search:"
	searchConsumerEnd    = "search;" // the first name after all with the prefix
	searchConsumerDays   = 7

	searchFileName = "search.db"
	// How many titles are read and written at a time.
	searchFillBatch   = 2000
	searchFollowBatch = 2000
	// A search takes this many changed titles in before it answers; more are
	// left to the worker, and it answers from what the file has.
	searchFollowInline = 100
	// The database takes the file's word this often while titles change, and
	// the numbers in memory are saved this often.
	searchWordEvery = 30 * time.Second
	searchSaveEvery = time.Hour
	// A fill that failed (a full disk) is tried again after this long.
	searchFillRest = 10 * time.Minute
)

// searchLanguage is what the file has to know of the folding of names.
var searchLanguage = searchfile.Language{Article: isSearchArticle, Unspaced: isUnspacedSearchRune}

var searchKinds = map[string]searchfile.Kind{
	string(core.TypeMovie): searchfile.Movie, string(core.TypeShow): searchfile.Show,
	string(core.TypeSeason): searchfile.Season, string(core.TypeEpisode): searchfile.Episode,
}

// searchFile is the catalogue's search file and the work of keeping it.
type searchFile struct {
	path string // "" keeps it in memory
	node string

	mu    sync.Mutex // one opens, fills or follows at a time
	index atomic.Pointer[searchfile.Index]
	name  string // of this server's row among the journal's readers

	closed    bool // mu
	starting  atomic.Bool
	restUntil atomic.Int64
	gen       uint64 // the catalogue's write generation at the last look
	looked    time.Time
	worded    time.Time
	saved     time.Time
}

// WithSearchFile puts the search file into dir. node tells the servers of one
// database apart.
func WithSearchFile(dir, node string) Option {
	return func(c *Catalog) { c.searchFile.path, c.searchFile.node = filepath.Join(dir, searchFileName), node }
}

// errSearchFileLost says that the database is not, or no longer, the one the
// file followed.
var errSearchFileLost = errors.New("the search file belongs to another state of the database")

// namesIndex returns the search file, or nil while it is being filled. In
// memory (tests and tools) it is filled here and now.
func (c *Catalog) namesIndex(ctx context.Context) (*searchfile.Index, error) {
	f := &c.searchFile
	if ix := f.index.Load(); ix != nil {
		return ix, nil
	}
	if f.path != "" {
		c.startSearchFile(ctx)
		return nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ix := f.index.Load(); ix != nil {
		return ix, nil
	}
	if f.closed {
		return nil, nil
	}
	if err := c.openSearchFile(ctx); err != nil {
		return nil, err
	}
	return f.index.Load(), nil
}

// startSearchFile opens the file, or fills a new one, behind the server.
func (c *Catalog) startSearchFile(ctx context.Context) {
	f := &c.searchFile
	if f.index.Load() != nil || time.Now().UnixNano() < f.restUntil.Load() || !f.starting.CompareAndSwap(false, true) {
		return
	}
	if !c.beginBackground() {
		f.starting.Store(false)
		return
	}
	go func() {
		defer c.background.Done()
		defer f.starting.Store(false)
		ctx, cancel := c.publicationLifecycleContext(ctx)
		defer cancel()
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.index.Load() != nil || f.closed {
			return
		}
		if err := c.openSearchFile(ctx); err != nil && ctx.Err() == nil {
			f.restUntil.Store(time.Now().Add(searchFillRest).UnixNano())
			c.log.Error("search: the file of names could not be made; search answers without it and it is tried again", "path", f.path, "again_in", searchFillRest, "err", err)
		}
	}()
}

// openSearchFile opens the file if it goes on from where this database is, and
// else fills a new one. The caller holds searchFile.mu.
func (c *Catalog) openSearchFile(ctx context.Context) error {
	f := &c.searchFile
	began := time.Now()
	ix, err := searchfile.Open(ctx, f.path, searchLanguage)
	if err != nil {
		return err
	}
	if ix.State().Ready {
		if err = c.resumeSearchFile(ctx, ix); err == nil {
			f.index.Store(ix)
			f.saved = time.Now()
			c.log.Info("search: the file of names is open", "titles", ix.Snapshot().Len(), "took", time.Since(began).Round(time.Millisecond))
			return nil
		}
		if ctx.Err() != nil {
			_ = ix.Close()
			return ctx.Err()
		}
		c.log.Info("search: a new file of names is made", "why", err)
		if err := errors.Join(ix.Close(), searchfile.Remove(f.path)); err != nil {
			return err
		}
		if ix, err = searchfile.Open(ctx, f.path, searchLanguage); err != nil {
			return err
		}
	}
	if err := c.fillSearchFile(ctx, ix); err != nil {
		_ = ix.Close()
		if f.path != "" {
			err = errors.Join(err, searchfile.Remove(f.path))
		}
		return err
	}
	f.index.Store(ix)
	f.saved = time.Now()
	c.log.Info("search: the file of names is filled", "titles", ix.Snapshot().Len(), "memory_mb", ix.Snapshot().Bytes()>>20, "took", time.Since(began).Round(time.Millisecond))
	return nil
}

// searchReader is this server's row among the journal's readers.
type searchReader struct {
	name     string
	position int64
	word     int64
}

func (c *Catalog) searchReaderPrefix() string { return searchConsumerPrefix + c.searchFile.node + "@" }

func (c *Catalog) readSearchReader(ctx context.Context) (*searchReader, error) {
	prefix := c.searchReaderPrefix()
	var r searchReader
	err := c.db.QueryRowContext(ctx, `SELECT name,pos,epoch FROM `+titleChangeConsumers+` WHERE name>=? AND name<? ORDER BY name DESC LIMIT 1`,
		prefix, nextSearchPrefix(prefix)).Scan(&r.name, &r.position, &r.word)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// databaseDay is the day by the database's clock, one for all its servers.
func (c *Catalog) databaseDay(ctx context.Context) (day int64, err error) {
	query := `SELECT CAST(strftime('%s','now') AS INTEGER)/86400`
	if store.DialectOf(c.db) == store.Postgres {
		query = `SELECT CAST(EXTRACT(EPOCH FROM now()) AS BIGINT)/86400`
	}
	return day, c.db.QueryRowContext(ctx, query).Scan(&day)
}

func newSearchWord() int64 { return rand.Int64N(1<<62) + 1 }

// fillSearchFile reads every title into an empty file. The journal is followed
// from before the first read, so what changes meanwhile is read again after it.
func (c *Catalog) fillSearchFile(ctx context.Context, ix *searchfile.Index) error {
	f := &c.searchFile
	day, err := c.databaseDay(ctx)
	if err != nil {
		return err
	}
	prefix := c.searchReaderPrefix()
	if _, err := c.db.ExecContext(ctx, `DELETE FROM `+titleChangeConsumers+` WHERE name>=? AND name<?`, prefix, nextSearchPrefix(prefix)); err != nil {
		return err
	}
	f.name = prefix + strconv.FormatInt(day, 10)
	journal := &Mirror{db: c.db}
	word, err := journal.RegisterTitleChanges(ctx, f.name)
	if err != nil {
		return err
	}
	position, err := journal.TitleChangePosition(ctx)
	if err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE `+titleChangeConsumers+` SET pos=? WHERE name=?`, position, f.name); err != nil {
		return err
	}
	series, err := c.searchSeries(ctx, nil)
	if err != nil {
		return err
	}
	return ix.Fill(ctx, searchfile.State{Word: word, Next: newSearchWord(), Applied: position}, series, func(ctx context.Context, after int64) ([]searchfile.Title, error) {
		for {
			titles, last, err := c.readSearchTitles(ctx, "t.key>? ORDER BY t.key LIMIT ?", after, searchFillBatch)
			if err != nil || last == 0 || len(titles) > 0 {
				return titles, err
			}
			after = last // nothing but adult titles
		}
	})
}

// resumeSearchFile takes up a file from an earlier start, or says why it
// cannot.
func (c *Catalog) resumeSearchFile(ctx context.Context, ix *searchfile.Index) error {
	reader, err := c.readSearchReader(ctx)
	if err != nil {
		return err
	}
	state := ix.State()
	if reader == nil || reader.word != state.Word && reader.word != state.Next || reader.position > state.Saved {
		return errSearchFileLost
	}
	position, err := (&Mirror{db: c.db}).TitleChangePosition(ctx)
	if err != nil {
		return err
	}
	from := state.Applied
	if reader.word == state.Word {
		from = state.Since
	}
	if position < from {
		return errSearchFileLost
	}
	if err := ix.LoadMemory(ctx); err != nil {
		return err
	}
	c.searchFile.name = reader.name
	if reader.word == state.Word {
		// The database may be older than the last titles written.
		written, err := ix.Written(ctx)
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(written, searchFollowBatch) {
			if err := c.applySearchChanges(ctx, ix, chunk, min(state.Saved, state.Since)); err != nil {
				return err
			}
		}
	}
	// The saved numbers are older than the names.
	return ix.Rewind(ctx, min(state.Saved, from))
}

// readSearchTitles reads titles as the file keeps them, and the last key read:
// adult titles are left out.
func (c *Catalog) readSearchTitles(ctx context.Context, where string, args ...any) ([]searchfile.Title, int64, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT t.key,t.type,t.adult,t.year,t.popularity,t.vote_count,t.collection_id,t.title,t.original_title,t.english_title
		FROM catalog_titles t WHERE `+where, args...)
	if err != nil {
		return nil, 0, err
	}
	var titles []searchfile.Title
	var last int64
	for rows.Next() {
		var t searchfile.Title
		var kind, title, original, english string
		var adult, votes int
		var popularity float64
		if err := rows.Scan(&t.Key, &kind, &adult, &t.Year, &popularity, &votes, &t.Series, &title, &original, &english); err != nil {
			rows.Close()
			return nil, 0, err
		}
		last = t.Key
		if t.Kind = searchKinds[kind]; adult != 0 || t.Kind == 0 {
			continue
		}
		if t.Kind != searchfile.Movie {
			t.Series = 0
		}
		t.Rank = int(quantizeSearchImpactRank(popularity, votes))
		t.Own = []string{foldedSearchName(title), foldedSearchName(original), foldedSearchName(english)}
		titles = append(titles, t)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil || len(titles) == 0 {
		return nil, last, err
	}
	keys := make([]core.RatingKey, len(titles))
	for i, t := range titles {
		keys[i] = core.RatingKey(t.Key)
	}
	in, bind := c.keyMembership("key", false, keys)
	order := " ORDER BY key,title"
	if store.DialectOf(c.db) != store.Postgres {
		order = " ORDER BY key,rowid"
	}
	alts, err := c.db.QueryContext(ctx, `SELECT key,title FROM catalog_alt_titles WHERE `+in+order, bind...)
	if err != nil {
		return nil, 0, err
	}
	defer alts.Close()
	at := map[int64]int{}
	for i, t := range titles {
		at[t.Key] = i
	}
	for alts.Next() {
		var key int64
		var name string
		if err := alts.Scan(&key, &name); err != nil {
			return nil, 0, err
		}
		if t := &titles[at[key]]; len(t.Other) < searchfile.MaxNames {
			t.Other = append(t.Other, foldedSearchName(name))
		}
	}
	return titles, last, alts.Err()
}

func foldedSearchName(name string) string { return strings.Join(searchWords(name), " ") }

// searchSeries reads the names of the film series that have two films or more;
// ids that are none get "". Without ids it reads all.
func (c *Catalog) searchSeries(ctx context.Context, ids []int64) (map[int64]string, error) {
	where, args := "", []any(nil)
	names := make(map[int64]string, len(ids))
	if ids != nil {
		keys := make([]core.RatingKey, len(ids))
		for i, id := range ids {
			keys[i], names[id] = core.RatingKey(id), ""
		}
		in, bind := c.keyMembership("collection_id", false, keys)
		where, args = " AND "+in, bind
	}
	rows, err := c.db.QueryContext(ctx, `SELECT collection_id,name FROM catalog_franchises WHERE member_count>=2`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = strings.TrimSuffix(foldedSearchName(name), " collection")
	}
	return names, rows.Err()
}

// applySearchChanges reads the titles again and writes what differs. applied is
// the position the file has then come to.
func (c *Catalog) applySearchChanges(ctx context.Context, ix *searchfile.Index, keys []int64, applied int64) error {
	titleKeys := make([]core.RatingKey, len(keys))
	for i, key := range keys {
		titleKeys[i] = core.RatingKey(key)
	}
	var titles []searchfile.Title
	if len(keys) > 0 {
		in, args := c.keyMembership("t.key", false, titleKeys)
		var err error
		if titles, _, err = c.readSearchTitles(ctx, in, args...); err != nil {
			return err
		}
	}
	found := make(map[int64]bool, len(titles))
	series := map[int64]bool{}
	for _, t := range titles {
		found[t.Key] = true
		series[t.Series] = true
	}
	s := ix.Snapshot()
	for _, key := range keys {
		if ord, ok := s.Find(key); ok {
			series[s.Series(ord)] = true
		}
		if !found[key] {
			titles = append(titles, searchfile.Title{Key: key})
		}
	}
	delete(series, 0)
	batch := searchfile.Batch{Titles: titles, Applied: applied}
	if len(series) > 0 {
		ids := make([]int64, 0, len(series))
		for id := range series {
			ids = append(ids, id)
		}
		var err error
		if batch.Series, err = c.searchSeries(ctx, ids); err != nil {
			return err
		}
	}
	return ix.Apply(ctx, batch)
}

// followSearchChanges brings the file up to the journal, at most limit titles,
// and reports whether it has come to its end. The caller holds searchFile.mu.
func (c *Catalog) followSearchChanges(ctx context.Context, ix *searchfile.Index, limit int) (bool, error) {
	from := ix.State().Applied
	if store.DialectOf(c.db) == store.Postgres {
		return c.followPostgresSearchChanges(ctx, ix, from, limit)
	}
	for limit > 0 {
		page := min(limit, searchFollowBatch)
		rows, err := c.db.QueryContext(ctx, `SELECT key,seq FROM `+titleChangesTable+` WHERE seq>=? ORDER BY seq LIMIT ?`, from, page)
		if err != nil {
			return false, err
		}
		keys, last, err := scanSearchChanges(rows)
		if err != nil {
			return false, err
		}
		if len(keys) == 0 {
			return true, nil
		}
		from = last + 1
		if err := c.applySearchChanges(ctx, ix, keys, from); err != nil {
			return false, err
		}
		if len(keys) < page {
			return true, nil
		}
		limit -= len(keys)
	}
	return false, nil
}

// A PostgreSQL position is a transaction, and one transaction can change more
// titles than a batch holds. So the titles are read in key order, and the
// position moves when all are in: until then a crash reads them again.
func (c *Catalog) followPostgresSearchChanges(ctx context.Context, ix *searchfile.Index, from int64, limit int) (bool, error) {
	next, err := (&Mirror{db: c.db}).TitleChangePosition(ctx)
	if err != nil {
		return false, err
	}
	after := int64(0)
	for limit > 0 {
		page := min(limit, searchFollowBatch)
		rows, err := c.db.QueryContext(ctx, `SELECT key,seq FROM `+titleChangesTable+` WHERE seq>=? AND key>? ORDER BY key LIMIT ?`, from, after, page)
		if err != nil {
			return false, err
		}
		keys, _, err := scanSearchChanges(rows)
		if err != nil {
			return false, err
		}
		if len(keys) == 0 {
			return true, nil
		}
		applied := from
		if len(keys) < page {
			applied = next
		}
		if err := c.applySearchChanges(ctx, ix, keys, applied); err != nil {
			return false, err
		}
		if len(keys) < page {
			return true, nil
		}
		after = keys[len(keys)-1]
		limit -= len(keys)
	}
	return false, nil
}

func scanSearchChanges(rows *sql.Rows) (keys []int64, last int64, err error) {
	defer rows.Close()
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key, &last); err != nil {
			return nil, 0, err
		}
		keys = append(keys, key)
	}
	return keys, last, rows.Err()
}

// catchUpSearch takes the last few changes in before a search, so that a title
// just added is found. It waits for nobody: while the worker is at it, or
// behind many changes, the search answers from what the file has.
func (c *Catalog) catchUpSearch(ctx context.Context, ix *searchfile.Index) {
	f := &c.searchFile
	limit := searchFollowInline
	if f.path == "" {
		limit = 1 << 30
		f.mu.Lock()
	} else if !f.mu.TryLock() {
		return
	}
	defer f.mu.Unlock()
	if _, err := c.followSearchChanges(ctx, ix, limit); err != nil {
		if ctx.Err() == nil {
			c.log.Warn("search: could not take in the latest changes", "err", err)
		}
		return
	}
	if f.path == "" {
		if err := c.compareSearchSeries(ctx, ix); err != nil && ctx.Err() == nil {
			c.log.Warn("search: could not read the names of film series", "err", err)
		}
	}
}

// compareSearchSeries finds the series whose name alone changed: the journal
// notes films, not names of series.
func (c *Catalog) compareSearchSeries(ctx context.Context, ix *searchfile.Index) error {
	now, err := c.searchSeries(ctx, nil)
	if err != nil {
		return err
	}
	had, err := ix.SeriesNames(ctx)
	if err != nil {
		return err
	}
	changed := map[int64]string{}
	for id, name := range now {
		if had[id] != name {
			changed[id] = name
		}
	}
	for id := range had {
		if _, ok := now[id]; !ok {
			changed[id] = ""
		}
	}
	if len(changed) == 0 {
		return nil
	}
	return ix.Apply(ctx, searchfile.Batch{Series: changed, Applied: ix.State().Applied})
}

// RunSearchFile keeps the search file until ctx ends.
func (c *Catalog) RunSearchFile(ctx context.Context) {
	if c.searchFile.path == "" {
		return
	}
	ctx = store.WithBackgroundDB(ctx)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		c.keepSearchFile(ctx, time.Now(), false)
		select {
		case <-ctx.Done():
			// What is in memory is kept for the next start.
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			c.keepSearchFile(last, time.Now(), true)
			return
		case <-tick.C:
		}
	}
}

// keepSearchFile is one look of the worker. It asks the database nothing while
// nothing has been written, but for one look in five minutes.
func (c *Catalog) keepSearchFile(ctx context.Context, now time.Time, closing bool) {
	f := &c.searchFile
	ix := f.index.Load()
	if ix == nil {
		if !closing {
			c.startSearchFile(ctx)
		}
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.index.Load() != ix {
		return
	}
	gen := c.writeGen.Load()
	if gen != f.gen || now.Sub(f.looked) >= 5*time.Minute {
		f.gen, f.looked = gen, now
		if !closing {
			done, err := c.followSearchChanges(ctx, ix, 10*searchFollowBatch)
			if err != nil {
				c.searchFileFailed(ctx, ix, err)
				return
			}
			if !done {
				f.looked = time.Time{}
			}
		}
	}
	save := closing || now.Sub(f.saved) >= searchSaveEvery
	state := ix.State()
	if state.Applied == state.Since && !(save && state.Saved != state.Applied) || !save && now.Sub(f.worded) < searchWordEvery {
		return
	}
	f.worded = now
	if err := c.settleSearchFile(ctx, ix, save); err != nil {
		c.searchFileFailed(ctx, ix, err)
	}
	if save {
		f.saved = now
	}
}

// settleSearchFile gives the database the file's next word, and with save also
// the position from which the journal is still needed.
func (c *Catalog) settleSearchFile(ctx context.Context, ix *searchfile.Index, save bool) error {
	f := &c.searchFile
	if save {
		if err := c.compareSearchSeries(ctx, ix); err != nil {
			return err
		}
		if _, err := ix.SaveMemory(ctx); err != nil {
			return err
		}
	}
	day, err := c.databaseDay(ctx)
	if err != nil {
		return err
	}
	state := ix.State()
	name := c.searchReaderPrefix() + strconv.FormatInt(day, 10)
	var taken int64
	if err := store.RunBackgroundTx(ctx, c.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE `+titleChangeConsumers+` SET name=?,epoch=?,pos=? WHERE name=? AND epoch IN (?,?)`,
			name, state.Next, state.Saved, f.name, state.Word, state.Next)
		if err != nil {
			return err
		}
		if taken, err = result.RowsAffected(); err != nil || taken == 0 {
			return err
		}
		// Servers that stayed away too long. The day is in their name.
		rows, err := tx.QueryContext(ctx, `SELECT name FROM `+titleChangeConsumers+` WHERE name>=? AND name<?`, searchConsumerPrefix, searchConsumerEnd)
		if err != nil {
			return err
		}
		var gone []string
		for rows.Next() {
			var other string
			if err := rows.Scan(&other); err != nil {
				rows.Close()
				return err
			}
			if seen, err := strconv.ParseInt(other[strings.LastIndexByte(other, '@')+1:], 10, 64); err == nil && seen < day-searchConsumerDays {
				gone = append(gone, other)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, other := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+titleChangeConsumers+` WHERE name=?`, other); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if taken == 0 {
		return errSearchFileLost
	}
	f.name = name
	if err := ix.TakeWord(ctx, newSearchWord()); err != nil {
		return err
	}
	if save {
		return pruneTitleChanges(ctx, c.db)
	}
	return nil
}

// searchFileFailed ends a file that cannot go on; the next look makes a new one.
func (c *Catalog) searchFileFailed(ctx context.Context, ix *searchfile.Index, err error) {
	if ctx.Err() != nil {
		return
	}
	if !errors.Is(err, errSearchFileLost) && !searchfile.Damaged(err) {
		c.log.Warn("search: could not bring the file of names up to date; it is tried again", "err", err)
		return
	}
	c.log.Warn("search: the file of names is of no use any more and is made again", "err", err)
	f := &c.searchFile
	f.index.Store(nil)
	if removed := errors.Join(ix.Close(), searchfile.Remove(f.path)); removed != nil {
		c.log.Warn("search: could not delete the old file of names", "err", removed)
	}
}

// closeSearchFile closes the file with the catalogue.
func (c *Catalog) closeSearchFile() {
	f := &c.searchFile
	f.mu.Lock()
	defer f.mu.Unlock()
	if ix := f.index.Swap(nil); ix != nil {
		if err := ix.Close(); err != nil {
			c.log.Warn("search: close the file of names", "err", err)
		}
	}
	f.closed = true
}
