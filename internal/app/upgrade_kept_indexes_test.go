package app

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// exchangePreviousTitleIndexes is v0.4.1's own exchange, as its server makes it after
// the first start (internal/catalog/titleidx.go there).
const exchangePreviousTitleIndexes = `
CREATE INDEX catalog_titles_type_year ON catalog_titles(type, browsable, adult, year DESC, key);
CREATE INDEX catalog_titles_type_lang ON catalog_titles(type, browsable, adult, language, key);
CREATE INDEX catalog_titles_type_runtime ON catalog_titles(type, browsable, adult, runtime_sec, key);
CREATE INDEX catalog_titles_type_status ON catalog_titles(type, browsable, adult, status, key);
CREATE INDEX catalog_titles_console_year_title ON catalog_titles(type, browsable, adult, year DESC, sort_title ASC, key, rating, runtime_sec, language, vote_count, release_known, released_ts);
CREATE INDEX catalog_titles_warm_queue ON catalog_titles(popularity DESC, vote_count DESC) WHERE detail=0 AND browsable=1 AND adult=0;
CREATE INDEX catalog_titles_child_pop ON catalog_titles(type, browsable, popularity DESC) WHERE type IN ('season','episode');
DROP INDEX catalog_titles_type_browse_year;
DROP INDEX catalog_titles_type_browse_lang;
DROP INDEX catalog_titles_type_browse_runtime;
DROP INDEX catalog_titles_console_status;
DROP INDEX catalog_titles_console_year_title_page;
DROP INDEX catalog_titles_browse_warm;
DROP INDEX catalog_titles_type_browse_pop;
DROP INDEX catalog_titles_console_pop_page;
INSERT INTO catalog_meta(k,v) VALUES('title_indexes_swapped','1766500000');`

// A database keeps every index that v0.4.1 made in it, through the upgrade and the next
// start: v0.4.1 names many of them in its statements, and never builds one again. A new
// database gets none that Ether retired.
func TestUpgradeKeepsTheIndexesOfThePreviousRelease(t *testing.T) {
	for _, exchanged := range []bool{false, true} {
		name := "never exchanged"
		if exchanged {
			name = "exchanged"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := releaseLibrary(t, "v0.4.1", 1)
			old, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ether.db"))
			if err != nil {
				t.Fatal(err)
			}
			if exchanged {
				if _, err := old.ExecContext(ctx, exchangePreviousTitleIndexes); err != nil {
					t.Fatal(err)
				}
			}
			before := retiredIndexesIn(t, ctx, old)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if len(before) < 60 {
				t.Fatalf("only %d indexes of the previous release are retired", len(before))
			}
			for _, start := range []string{"the upgrade", "the next start"} {
				db := openAsServer(t, dir)
				if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
					t.Fatal(err)
				}
				after := retiredIndexesIn(t, ctx, db)
				for index := range before {
					if !after[index] {
						t.Errorf("%s dropped %s", start, index)
					}
				}
				for index := range after {
					if !before[index] {
						t.Errorf("%s built %s, which is retired", start, index)
					}
				}
				if missing, err := store.MissingIndexes(ctx, db); err != nil || len(missing) != 0 {
					t.Errorf("after %s a repair would build %v, %v", start, missing, err)
				}
				if status := store.OnlineUpgrade(ctx, db); status.Pending() {
					t.Errorf("after %s the upgrade isn't finished: %+v", start, status)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	db := openAsServer(t, t.TempDir())
	defer db.Close()
	if indexes := retiredIndexesIn(t, t.Context(), db); len(indexes) != 0 {
		t.Errorf("a new database has %v", indexes)
	}
}

func retiredIndexesIn(t *testing.T, ctx context.Context, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='index'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	names := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if store.IndexRetired(store.SQLite, name) {
			names[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}
