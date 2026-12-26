package store

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// slowDisk has the pool's openings wait until the disk answers, one word on answers for
// each, or for ever when it is closed. begun counts them.
func slowDisk(pool *sqliteConns) (answers chan struct{}, begun *atomic.Int32) {
	quick := pool.open
	answers, begun = make(chan struct{}), new(atomic.Int32)
	pool.open = func(ctx context.Context) (*sqliteConn, error) {
		begun.Add(1)
		select {
		case <-answers:
			return quick(ctx)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return answers, begun
}

// On a slow disk opening a connection takes longer than some callers wait. One that tried
// again every second left an opening behind each time, until those had every place of the
// pool and read the schema all at once: a player's report got no answer for 30 s. Now the
// next caller waits for the one that is under way.
func TestCallersThatGaveUpLeaveNoRowOfOpenings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _ := newTestConns(16)
		long, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		answers, begun := slowDisk(pool)
		for range 14 {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if _, err := pool.take(ctx, true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the impatient caller got %v", err)
			}
			cancel()
		}
		if n := begun.Load(); n != 1 {
			t.Errorf("%d connections are being opened for callers that have all left, want 1", n)
		}
		type taken struct {
			conn *sqliteConn
			err  error
		}
		reports := make(chan taken, 2)
		report := func() {
			conn, err := pool.take(t.Context(), false)
			reports <- taken{conn, err}
		}
		go report()
		synctest.Wait()
		if n := begun.Load(); n != 1 {
			t.Errorf("the report had a connection opened of its own, the %dth", n)
		}
		// Two who wait need two.
		go report()
		synctest.Wait()
		if n := begun.Load(); n != 2 {
			t.Errorf("%d connections are being opened for two callers", n)
		}
		close(answers)
		for range 2 {
			got := <-reports
			if got.err != nil {
				t.Fatal(got.err)
			}
			defer pool.put(got.conn, true)
		}
		if err := pool.put(long, true); err != nil {
			t.Fatal(err)
		}
	})
}

// The one under way is somebody's again: in the line of those that read the schema it goes
// before what nobody waits for. When it fails, whoever counted on it opens one.
func TestAnOpeningLeftBehindServesTheNextCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _ := newTestConns(4)
		long, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		quick, fail := pool.open, make(chan struct{})
		var first func() bool
		pool.open = func(ctx context.Context) (*sqliteConn, error) {
			first = firstInLine(ctx)
			select {
			case <-fail:
				return nil, errors.New("the disk is gone")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, err := pool.take(ctx, false)
			left <- err
		}()
		synctest.Wait()
		if !first() {
			t.Error("a connection that somebody waits for stands behind the others")
		}
		cancel()
		<-left
		if first() {
			t.Error("a connection that nobody waits for stands before the others")
		}
		next := make(chan error, 1)
		go func() {
			conn, err := pool.take(t.Context(), false)
			if err == nil {
				err = pool.put(conn, true)
			}
			next <- err
		}()
		synctest.Wait()
		if !first() {
			t.Error("the next caller counts on it, and it stands behind the others")
		}
		pool.mu.Lock()
		pool.open = quick
		pool.mu.Unlock()
		close(fail)
		if err := <-next; err != nil {
			t.Fatal(err)
		}
		if err := pool.put(long, true); err != nil {
			t.Fatal(err)
		}
	})
}

// Where several are in use, one or two more are ready before anybody needs them: a list
// or a count can keep one for minutes, and then a disk that is busy with them has to read
// the schema for whoever comes next.
func TestAConnectionIsReadyBesideLongReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _ := newTestConns(6)
		answers, begun := slowDisk(pool)
		close(answers)
		var long []*sqliteConn
		read := func() {
			t.Helper()
			conn, err := pool.take(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			long = append(long, conn)
			synctest.Wait()
		}
		read()
		read()
		if n := begun.Load(); n != 2 {
			t.Fatalf("%d connections for two reads: a quiet server opens none ahead", n)
		}
		read()
		if n := begun.Load(); n != 5 {
			t.Fatalf("%d connections were opened for three reads, want two more", n)
		}
		_, begun = slowDisk(pool) // the reads keep it busy from here on
		read()
		// Whoever reports what is playing doesn't wait for the disk.
		conn, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.put(conn, true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := begun.Load(); n != 1 {
			t.Errorf("%d are being opened ahead, want the one place that is left", n)
		}
		for _, conn := range long {
			if err := pool.put(conn, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := pool.close(); err != nil {
			t.Fatal(err)
		}
	})
}
