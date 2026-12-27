package livetv

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// placedStream is a stream on the only connection of a source with counted logins.
func placedStream(t *testing.T, s *Service) (l *loginLease, cut context.Context) {
	t.Helper()
	src := Source{ID: "pool", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "one", Password: "secret"},
		Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
	s.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
	l, err := s.leaseLogin(t.Context(), src.ID, "https://panel.example/live/one/secret/1.ts", http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	cut, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.loginPool.mu.Lock()
	l.grants[&inputGrant{cancel: cancel}] = struct{}{}
	s.loginPool.mu.Unlock()
	return l, cut
}

func TestLiveStreamOutlivesABusyDatabase(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("synctest bubbles cannot own PostgreSQL connections; TestLoginPlaceRenewal asks PostgreSQL")
	}
	for _, tc := range []struct {
		name   string
		held   time.Duration
		others bool // another server could use the connection
		taken  bool // another holder has the place afterwards
		lives  bool
		failed int // a run of failed renewals is told once
	}{
		{name: "six seconds", held: 16 * time.Second, lives: true}, // the first renewal is due after ten
		{name: "forty seconds", held: 40 * time.Second, lives: true, failed: 1},
		{name: "until the place has run out", held: 46 * time.Second, others: true, failed: 1},
		{name: "an hour on a server that is alone", held: time.Hour, lives: true, failed: 1},
		{name: "somebody else has the place", held: time.Second, taken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenMemory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				var log lockedBuffer
				s := testService(t, Options{DB: db, Logger: slog.New(slog.NewTextHandler(&log, nil)), Now: time.Now, Alone: func() bool { return !tc.others }})
				defer func() {
					s.Close()
					synctest.Wait()
				}()
				l, cut := placedStream(t, s)
				conn, err := db.Conn(context.Background()) // the only one there is
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(tc.held)
				if tc.taken {
					if _, err := conn.ExecContext(context.Background(), `UPDATE livetv_login_slots SET holder='another node'`); err != nil {
						t.Fatal(err)
					}
				}
				conn.Close()
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				if lives := cut.Err() == nil && !l.lost.Load(); lives != tc.lives {
					t.Errorf("the stream lives: %v, want %v\n%s", lives, tc.lives, log.String())
				}
				failed := strings.Count(log.String(), "could not be renewed")
				lost := strings.Count(log.String(), "its provider connection was lost")
				if failed != tc.failed || (lost == 1) == tc.lives {
					t.Errorf("log tells %d failed renewals and %d ends:\n%s", failed, lost, log.String())
				}
			})
		})
	}
}

// The place itself, on either database: it goes on for its holder while it
// counts, and for nobody else.
func TestLoginPlaceRenewal(t *testing.T) {
	s := testService(t, Options{})
	l, _ := placedStream(t, s)
	renewed := func(when string, now time.Time, want bool) {
		t.Helper()
		if held, err := s.renewLoginSlot(t.Context(), l, now); err != nil || held != want {
			t.Fatalf("%s: held %v, want %v (%v)", when, held, want, err)
		}
	}
	start := time.Now()
	renewed("after ten seconds", start.Add(10*time.Second), true)
	renewed("just before it runs out", start.Add(54*time.Second), true)
	renewed("after it has run out, and nobody took it", start.Add(200*time.Second), true)
	// It ran out while the database was away, and a second stream comes first.
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	s.loginPool.mu.Lock()
	l.until = start
	s.loginPool.mu.Unlock()
	if other, err := s.leaseLogin(t.Context(), l.source, "https://panel.example/live/one/secret/2.ts", http.Header{}); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the only connection was given to a second stream: %v, %v", other, err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET holder='another node'`); err != nil {
		t.Fatal(err)
	}
	renewed("when somebody else has it", start.Add(60*time.Second), false)
}
