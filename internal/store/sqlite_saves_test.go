package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// takeAll holds every connection of the shared pool in the middle of a read.
func takeAll(ctx context.Context, t *testing.T, db *sql.DB) (giveBack func()) {
	t.Helper()
	var held []func()
	for range sqliteIdleConns {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_schema`)
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		held = append(held, func() { rows.Close(); conn.Close() })
	}
	return func() {
		for _, done := range held {
			done()
		}
	}
}

func openForSaves(ctx context.Context, t *testing.T) (*sql.DB, *sqliteConns, *savePools) {
	t.Helper()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE saved(id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	KeepForSaves(ctx, db, poolTestGuard)
	pool := sqlitePoolOf(db)
	return db, pool, pool.saves.Load()
}

// With every connection in the middle of a long read, a save and what it reads get one,
// and nobody else does.
func TestASaveHasAConnectionWhenAllAreTaken(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, pool, saves := openForSaves(ctx, t)
	giveBack := takeAll(ctx, t, db)
	press, answered := WithPressed(ctx)
	defer answered()
	for i := range 3 {
		tx, err := db.BeginTx(press, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(press, `INSERT INTO saved VALUES(?)`, i); err != nil {
			t.Fatal(err)
		}
		// What it reads beside its transaction takes the others.
		var n int
		if err := db.QueryRowContext(press, `SELECT COUNT(*) FROM saved`).Scan(&n); err != nil || n != i {
			t.Fatalf("%d rows, %v", n, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// A loop's write has the writer's turn like anybody's. Its read is no save.
	if _, err := db.ExecContext(ctx, `INSERT INTO saved VALUES(7)`); err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, what string) {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := db.ExecContext(ctx, `SELECT 1`); done <- err }()
		reach(ctx, t, what+" to wait", func() bool { _, waiting := poolState(pool); return waiting == 1 })
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("%s got %v", what, err)
		}
	}
	read(ctx, "a list")
	answered()
	read(press, "what goes on behind the answer")
	giveBack()
	for _, p := range []*sqliteConns{saves.writer, saves.pressed} {
		if held, waiting := poolState(p); held != 0 || waiting != 0 || len(p.idle) != p.capacity {
			t.Errorf("%d held, %d wait, %d of %d ready afterwards", held, waiting, len(p.idle), p.capacity)
		}
	}
}

// However many of them read, the writer finds one.
func TestReadsNeverTakeTheWritersConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, _, saves := openForSaves(ctx, t)
	giveBack := takeAll(ctx, t, db)
	defer giveBack()
	press, answered := WithPressed(ctx)
	defer answered()
	for range sqlitePressedConns {
		conn, err := db.Conn(press)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		rows, err := conn.QueryContext(press, `SELECT name FROM sqlite_schema`)
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		defer rows.Close()
	}
	if held, _ := poolState(saves.pressed); held != sqlitePressedConns {
		t.Fatalf("%d of the reads' connections are held", held)
	}
	if _, err := db.ExecContext(press, `INSERT INTO saved VALUES(1)`); err != nil {
		t.Fatal(err)
	}
}

// One that breaks is replaced before the next save, and whoever is about to replace the
// file finds all of them closed.
func TestConnectionsForSavesAreReplacedAndClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, pool, saves := openForSaves(ctx, t)
	broken := saves.writer.takeIdle(true)
	if err := (&stmtConn{pool: saves.writer, sqliteConn: broken}).Close(); err != nil {
		t.Fatal(err)
	}
	reach(ctx, t, "another in its place", func() bool {
		saves.writer.mu.Lock()
		defer saves.writer.mu.Unlock()
		return len(saves.writer.idle) == 1 && saves.writer.idle[0] != broken
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Raw(func(raw any) error {
		c := raw.(*stmtConn)
		if err := c.attach(ctx, true); err != nil {
			return err
		}
		c.retireWithCheckout()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range pool.withSaves() {
		p.mu.Lock()
		if p.live != 0 {
			t.Errorf("%d connections are open where the file is about to be replaced", p.live)
		}
		p.mu.Unlock()
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO saved VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range pool.withSaves() {
		if p.mu.Lock(); p.live != 0 || !p.closed {
			t.Errorf("%d connections are open after the close", p.live)
		}
		p.mu.Unlock()
	}
}

// The start doesn't wait for a slow disk without an end, and a save uses the shared pool
// until they are there.
func TestTheStartWaitsOnlySoLongForConnectionsForSaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, _ := newTestConns(4)
		quick, disk := root.open, make(chan struct{})
		root.open = func(ctx context.Context) (*sqliteConn, error) {
			select {
			case <-disk:
				return quick(ctx)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		began := time.Now()
		root.keepForSaves(t.Context(), 10*time.Second)
		if waited := time.Since(began); waited != 10*time.Second {
			t.Errorf("the start waited %v", waited)
		}
		saves := root.saves.Load()
		close(disk)
		synctest.Wait()
		if len(saves.writer.idle) != sqliteWriterConns || len(saves.pressed.idle) != sqlitePressedConns {
			t.Errorf("%d and %d are ready behind the start", len(saves.writer.idle), len(saves.pressed.idle))
		}
		if err := root.close(); err != nil {
			t.Fatal(err)
		}
	})
}
