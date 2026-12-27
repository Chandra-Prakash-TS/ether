package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/store"
)

type outageCluster struct {
	cluster.Cluster
	away  *bool
	other []cluster.Node
}

func (*outageCluster) Mode() string { return cluster.ModePostgres }

func (c *outageCluster) AllNodes(context.Context) ([]cluster.Node, error) {
	if *c.away {
		return nil, errors.New("connection refused")
	}
	return append([]cluster.Node{{ID: c.Self().ID, Live: true}}, c.other...), nil
}

type outageLock struct{ held bool }

func (l *outageLock) Held(context.Context) bool { return l.held }
func (l *outageLock) Release()                  { l.held = false }

// What plays goes on while the database is away, but only on a server that no
// other node could stand in for.
func TestLiveTVThroughADatabaseOutage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		other   []cluster.Node
		away    time.Duration
		unseen  bool // over before the monitor notices
		refused bool // another node has the lock afterwards
		plays   bool
	}{
		{name: "alone, ten seconds", away: 10 * time.Second, plays: true},
		{name: "alone, an hour", away: time.Hour, plays: true},
		{name: "alone, too short to be noticed", away: time.Second, unseen: true, plays: true},
		{name: "alone, the other node was silent before", other: []cluster.Node{{ID: "other"}}, away: 10 * time.Second, plays: true},
		{name: "alone, but another node has the place afterwards", away: 10 * time.Second, refused: true},
		{name: "one of two servers", other: []cluster.Node{{ID: "other", Live: true}}, away: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupTestApp(t, true)
			away, now := false, time.Unix(1_800_000_000, 0)
			a.cluster = &outageCluster{Cluster: a.cluster, away: &away, other: tc.other}
			a.dbAvail = store.NewAvailability(func() time.Time { return now })
			lock, refused := &outageLock{}, false
			p := newLiveTVPlacer(a)
			p.now = func() time.Time { return now }
			p.take = func(context.Context, bool) (liveTVPlaceLock, bool, error) {
				switch {
				case away:
					return nil, false, errors.New("connection refused")
				case refused:
					return nil, false, nil
				}
				lock = &outageLock{held: true}
				return lock, true, nil
			}
			t.Cleanup(p.release)
			p.step(t.Context())
			stream, done, err := a.admitLiveTVWork(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			done = sync.OnceFunc(done)
			defer done()
			context.AfterFunc(stream, done)

			away, lock.held = true, false // the lock ends with its session
			for range 10 {
				now = now.Add(tc.away / 10)
				if !tc.unseen {
					a.dbAvail.Fail(errors.New("connection refused"))
				}
				p.step(t.Context())
			}
			away, refused = false, tc.refused
			a.dbAvail.OK()
			p.step(t.Context())
			if plays := stream.Err() == nil; plays != tc.plays {
				t.Errorf("the stream plays: %v, want %v", plays, tc.plays)
			}
			if lock.held == tc.refused || a.liveTVWorkAllowed() == tc.refused {
				t.Errorf("afterwards: lock held %v, new streams allowed %v", lock.held, a.liveTVWorkAllowed())
			}
		})
	}
}
