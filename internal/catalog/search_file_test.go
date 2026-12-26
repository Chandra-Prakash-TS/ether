package catalog

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchServer is one start of a server on a database file with its search file
// beside it.
type searchServer struct {
	*Catalog
	dir string
	t   *testing.T
}

func startSearchServer(t *testing.T, dir string) *searchServer {
	t.Helper()
	db, err := store.OpenPath(t.Context(), filepath.Join(dir, "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(db, nil, config.Catalog{}, nil, WithSearchFile(dir, ""))
	if err != nil {
		t.Fatal(err)
	}
	s := &searchServer{Catalog: c, dir: dir, t: t}
	c.searchFile.mu.Lock()
	err = c.openSearchFile(t.Context())
	c.searchFile.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *searchServer) follow() *searchfile.Index {
	s.t.Helper()
	s.searchFile.mu.Lock()
	defer s.searchFile.mu.Unlock()
	ix := s.searchFile.index.Load()
	if done, err := s.followSearchChanges(s.t.Context(), ix, 1<<30); err != nil || !done {
		s.t.Fatal(done, err)
	}
	return ix
}

func (s *searchServer) settle(save bool) {
	s.t.Helper()
	if err := s.settleSearchFile(s.t.Context(), s.follow(), save); err != nil {
		s.t.Fatal(err)
	}
}

// stop ends the server as a crash does: nothing is saved.
func (s *searchServer) stop() {
	s.Close()
	if err := s.db.Close(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *searchServer) add(key core.RatingKey, name string) {
	s.t.Helper()
	typ := core.TypeMovie
	if key >= core.ShowKey(0) {
		typ = core.TypeShow
	}
	if err := s.upsertMany(s.t.Context(), []core.Title{{Key: key, Type: typ, Title: name, Released: time.Unix(1_000_000_000, 0), Popularity: float64(key % 90)}}, upsertOpts{browsable: true}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *searchServer) exec(q string, args ...any) {
	s.t.Helper()
	if _, err := s.db.ExecContext(s.t.Context(), q, args...); err != nil {
		s.t.Fatalf("%s: %v", q, err)
	}
}

// want compares the file with the database, title by title.
func (s *searchServer) want(why string) {
	s.t.Helper()
	ctx := s.t.Context()
	ix := s.follow()
	titles, _, err := s.readSearchTitles(ctx, "t.key>0 ORDER BY t.key")
	if err != nil {
		s.t.Fatal(err)
	}
	snapshot := ix.Snapshot()
	if snapshot.Len() != len(titles) {
		s.t.Fatalf("%s: the file has %d titles, the database %d", why, snapshot.Len(), len(titles))
	}
	words := map[string][]core.RatingKey{}
	for _, t := range titles {
		ord, ok := snapshot.Find(t.Key)
		if !ok || snapshot.Rank(ord) != t.Rank || snapshot.Kind(ord) != t.Kind || snapshot.Year(ord) != t.Year {
			s.t.Fatalf("%s: title %d is not what the database has", why, t.Key)
		}
		for _, name := range append(t.Own, t.Other...) {
			for _, word := range searchWords(name) {
				if !slices.Contains(words[word], core.RatingKey(t.Key)) {
					words[word] = append(words[word], core.RatingKey(t.Key))
				}
			}
		}
	}
	for word, keys := range words {
		set, err := ix.Match(ctx, snapshot, searchfile.Token(word, false), false)
		if err != nil {
			s.t.Fatal(err)
		}
		var got []core.RatingKey
		for _, ord := range set {
			got = append(got, core.RatingKey(snapshot.Key(ord)))
		}
		slices.Sort(keys)
		if !slices.Equal(got, keys) {
			s.t.Fatalf("%s: %q finds %v, want %v", why, word, got, keys)
		}
	}
	for _, gone := range []string{"vanished", "misspelt"} {
		if len(words[gone]) == 0 && snapshot.Names(gone) != 0 {
			s.t.Fatalf("%s: %q is still in the file", why, gone)
		}
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func movie(n int) core.RatingKey { return core.MovieKey(int64(n)) }

// The file has what the database has after any end of the server, and after the
// two were put back from copies of different age.
func TestSearchFileFollowsTheDatabase(t *testing.T) {
	filled := func(t *testing.T) *searchServer {
		s := startSearchServer(t, t.TempDir())
		for i := 1; i <= 40; i++ {
			s.add(movie(i), fmt.Sprintf("Pine House %d", i))
		}
		s.exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Vanished')`, movie(3))
		s.want("after the first titles")
		return s
	}
	change := func(s *searchServer, from, n int) {
		for i := from; i < from+n; i++ {
			s.add(movie(i), fmt.Sprintf("River %d", i))
		}
	}
	databaseFiles := func(dir string) string { return filepath.Join(dir, "ether.db") }
	// copied ends the server, so that its files are whole, and starts it again.
	reopen := func(s *searchServer) *searchServer {
		s.stop()
		return startSearchServer(s.t, s.dir)
	}

	t.Run("titles go, change and get other names", func(t *testing.T) {
		s := filled(t)
		defer s.stop()
		s.exec(`DELETE FROM catalog_alt_titles WHERE title='Vanished'`)
		s.exec(`DELETE FROM catalog_titles WHERE key=?`, movie(7))
		s.exec(`UPDATE catalog_titles SET title='Misspelt' WHERE key=?`, movie(8))
		s.want("after changes")
		s.exec(`UPDATE catalog_titles SET title='Spelt',popularity=80,adult=0 WHERE key=?`, movie(8))
		s.exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, movie(9))
		s.exec(`UPDATE catalog_titles SET key=? WHERE key=?`, movie(900), movie(10))
		s.want("after more changes")
	})
	t.Run("seasons and episodes", func(t *testing.T) {
		s := filled(t)
		defer s.stop()
		for i := range 5 {
			s.exec(`INSERT INTO catalog_titles(key,type,title,show_key,season,episode) VALUES(?,'episode',?,?,1,?)`, core.EpisodeKey(5, 1, i+1), fmt.Sprintf("The Storm %d", i), core.ShowKey(5), i+1)
		}
		s.want("after new episodes")
		s.exec(`UPDATE catalog_titles SET title='Calm' WHERE key=?`, core.EpisodeKey(5, 1, 2))
		s.exec(`DELETE FROM catalog_titles WHERE key=?`, core.EpisodeKey(5, 1, 3))
		s.want("after an episode got its name")
		before := s.position()
		s.exec(`UPDATE catalog_titles SET summary='Rain.',title='Calm' WHERE key=?`, core.EpisodeKey(5, 1, 2))
		if after := s.position(); after != before {
			t.Fatalf("an episode written again with the same name moved the journal from %d to %d", before, after)
		}
	})
	t.Run("crashes", func(t *testing.T) {
		s := filled(t)
		change(s, 20, 10)
		s = reopen(s)
		s.want("changes nobody had read")
		change(s, 25, 10)
		s.follow()
		s = reopen(s)
		s.want("changes that were read and not settled")
		change(s, 10, 5)
		s.settle(false)
		change(s, 12, 5)
		s = reopen(s)
		s.want("a word taken, numbers not saved")
		change(s, 1, 5)
		s.settle(true)
		s = reopen(s)
		s.want("everything saved")
		// The database took the next word and the server ended before the file did.
		s.exec(`UPDATE catalog_title_change_consumers SET epoch=? WHERE name=?`, s.searchFile.index.Load().State().Next, s.searchFile.name)
		change(s, 3, 5)
		first := s.searchFile.index.Load().State().Word
		s = reopen(s)
		s.want("between the two words")
		if s.searchFile.index.Load().State().Word != first {
			t.Fatal("a new file was made, the old one was good")
		}
		s.settle(true)
		s = reopen(s)
		s.want("after that")
		s.stop()
	})
	for _, after := range []int{3, 30} {
		t.Run(fmt.Sprintf("the database put back, then %d changes by another version", after), func(t *testing.T) {
			for _, settled := range []bool{false, true} {
				s := filled(t)
				s.settle(true)
				s.stop()
				old := filepath.Join(t.TempDir(), "old.db")
				copyFile(t, databaseFiles(s.dir), old)
				s = startSearchServer(t, s.dir)
				change(s, 1, 12)
				s.exec(`UPDATE catalog_titles SET title='Misspelt' WHERE key=?`, movie(38))
				s.follow()
				if settled {
					s.settle(false)
				}
				s.stop()
				_ = os.Remove(databaseFiles(s.dir) + "-wal")
				copyFile(t, old, databaseFiles(s.dir))
				db, err := store.OpenPath(t.Context(), databaseFiles(s.dir))
				if err != nil {
					t.Fatal(err)
				}
				for i := range after {
					if _, err := db.Exec(`UPDATE catalog_titles SET title=? WHERE key=?`, fmt.Sprintf("Lake %d", i), movie(5+i)); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				s = startSearchServer(t, s.dir)
				s.want(fmt.Sprintf("settled %v", settled))
				s.stop()
			}
		})
	}
	t.Run("an older search file put back", func(t *testing.T) {
		s := filled(t)
		s.settle(true)
		s.stop()
		old := filepath.Join(t.TempDir(), "old-search.db")
		copyFile(t, filepath.Join(s.dir, searchFileName), old)
		s = startSearchServer(t, s.dir)
		change(s, 1, 12)
		s.settle(true)
		s.stop()
		_ = os.Remove(filepath.Join(s.dir, searchFileName) + "-wal")
		copyFile(t, old, filepath.Join(s.dir, searchFileName))
		s = startSearchServer(t, s.dir)
		s.want("with the older file")
		s.stop()
	})
	t.Run("both copied, and both go on", func(t *testing.T) {
		s := filled(t)
		s.settle(true)
		s.stop()
		other := t.TempDir()
		for _, name := range []string{"ether.db", searchFileName} {
			copyFile(t, filepath.Join(s.dir, name), filepath.Join(other, name))
		}
		for i, dir := range []string{s.dir, other} {
			s := startSearchServer(t, dir)
			change(s, 1+10*i, 7+i)
			s.settle(true)
			s = reopen(s)
			s.want(dir)
			s.stop()
		}
	})
	t.Run("away too long", func(t *testing.T) {
		s := filled(t)
		s.settle(true)
		word := s.searchFile.index.Load().State().Word
		s.exec(`UPDATE catalog_title_change_consumers SET name='search:elsewhere@5'||substr(name,1,0) WHERE name=?`, s.searchFile.name)
		s.stop()
		s = startSearchServer(t, s.dir)
		if s.searchFile.index.Load().State().Word == word {
			t.Fatal("a server whose place in the journal is gone went on with its old file")
		}
		change(s, 4, 3)
		s.settle(true)
		var others int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM catalog_title_change_consumers WHERE name LIKE 'search:elsewhere%'`).Scan(&others); err != nil || others != 0 {
			t.Fatal("a server away for years still keeps the journal from being cleared", others, err)
		}
		s.want("with a new file")
		s.stop()
	})
}

func (s *searchServer) position() int64 {
	s.t.Helper()
	position, err := (&Mirror{db: s.db}).TitleChangePosition(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return position
}

// The journal is cleared in pieces behind its slowest reader.
func TestTitleChangesAreClearedInPieces(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO catalog_title_changes(key,seq) SELECT i,i FROM n`, 2*prunedAtOnce+10)
	s.settle(true)
	var left int
	if err := s.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM catalog_title_changes`).Scan(&left); err != nil || left != 1 {
		t.Fatal(left, err)
	}
}
