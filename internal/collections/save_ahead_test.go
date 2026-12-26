package collections

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// While SQLite writes nobody else can save. So a long list reads what it needs of each of its
// titles before it is written, however many of them come or go.
func TestALongListIsReadBeforeItIsWritten(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	made, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	const films, listed = 6000, 1000
	for _, query := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
			INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts,summary)
			SELECT ?2+i,'movie','Film '||i,'film '||i,1,1000+i,printf('%.1500c','x') FROM n`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
			INSERT INTO catalog_home_release(key,checked,earliest_ts) SELECT ?2+i,1,2000+i FROM n`,
	} {
		if _, err := made.ExecContext(ctx, query, films, int64(core.MovieKey(0))); err != nil {
			t.Fatal(err)
		}
	}
	if err := made.Close(); err != nil {
		t.Fatal(err)
	}
	list := func(from int) (keys []core.RatingKey) {
		for n := range listed {
			keys = append(keys, core.MovieKey(int64(1+(from+n*(films/listed))%films)))
		}
		return keys
	}

	// One connection that keeps every page it has read, as the system does with the file.
	open := func(t *testing.T) (*Service, func() int) {
		db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=cache_size(-500000)&_pragma=mmap_size(0)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		return &Service{db: db, now: time.Now}, func() (read int) {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.Raw(func(c any) error {
				read, _, err = c.(sqlite.DBStatus).Status(sqlite.DBStatusCacheMiss, true)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return read
		}
	}
	first, _ := open(t)
	row, err := first.insertRow(ctx, core.CollectionSpec{Name: "Long", MediaType: MediaMovie, Refresh: RefreshDaily,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := row.id
	if _, err := first.db.ExecContext(ctx, `UPDATE collections_specs SET browse_mode=1 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	var stored []core.RatingKey
	save := func(s *Service, ctx context.Context, keys []core.RatingKey) {
		t.Helper()
		if _, err := s.saveBuild(ctx, id, row.rawSpec, row.rawSpec, keys, nil, len(keys), nil, "of "+keys[0].String(), time.Now()); err != nil {
			t.Fatal(err)
		}
		stored = keys
	}
	for _, step := range []struct {
		name string
		keys []core.RatingKey
	}{{"a new list", list(0)}, {"half of it is another", append(list(0)[:listed/2:listed/2], list(2)[listed/2:]...)}} {
		s, pages := open(t)
		pages()
		s.readAhead(ctx, id, step.keys, nil, nil)
		ahead := pages()
		save(s, ctx, step.keys)
		if written := pages(); ahead < listed || written > ahead/10 {
			t.Errorf("%s: %d pages before the save, and %d in it", step.name, ahead, written)
		}
		got, _, err := s.loadMembers(ctx, id)
		if err != nil || len(got) != len(stored) || got[len(got)-1] != stored[len(stored)-1] {
			t.Errorf("%s: %d titles stored (%v)", step.name, len(got), err)
		}
	}
	// The save does so by itself.
	made, err = store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer made.Close()
	counted, stats := store.WithQueryStats(ctx)
	save(&Service{db: made, now: time.Now}, counted, list(4))
	for _, query := range titlesOfList {
		if !slices.ContainsFunc(stats.Statements(), func(s store.StatementStat) bool { return strings.Contains(s.SQL, query) }) {
			t.Errorf("not read before the save: %s", query)
		}
	}
}
