package plex

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

// How long the copies of a picked version have, counted from the press and not from
// each request the app makes for it. A test shortens them.
var (
	// pickedVersionWait is all they get, and what they get while no other version is
	// known to be ready.
	pickedVersionWait = frontend.PickedVersionWait
	// pickedSilentWait is what they get when one is, unless a copy delivers by then.
	pickedSilentWait = frontend.PickedSilentWait
	// pickedDecisionWait is left for the decision when the queue took the rest.
	pickedDecisionWait = time.Second
)

// pressMemory is how long a press may be under way before the next request for the same
// version counts as a new one.
const pressMemory = 15 * time.Second

type pressKey struct {
	playIdentityKey
	selector string
}

type press struct {
	queueItem int64
	*frontend.PickedPress
}

// pickedPresses knows when a version that is being opened was pressed.
type pickedPresses struct {
	mu    sync.Mutex
	under *lru.Cache[pressKey, press]
}

// began is the press under way. A new queue item is a new press.
func (p *pickedPresses) began(k pressKey, queueItem int64, now time.Time) *frontend.PickedPress {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under == nil {
		p.under = lru.New(lru.Options[pressKey, press]{MaxEntries: 4 * frontend.MaxPlayQueues})
	}
	at, ok := p.under.Get(k)
	if !ok || at.Took(now) > pressMemory || queueItem != 0 && at.queueItem != queueItem {
		at = press{queueItem, frontend.NewPickedPress(now)}
		p.under.Add(k, at)
	}
	return at.PickedPress
}

func (p *pickedPresses) end(k pressKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under != nil {
		p.under.Remove(k)
	}
}

type arrivingSource interface {
	SourceArriving(*frontend.User, frontend.RatingKey, frontend.ClientCaps) (arriving, disk bool)
}

// withPickedPatience ends the returned context when the copies of a picked version have
// had their time. A copy that delivers is no broken one: it keeps the full time.
func (s *Server) withPickedPatience(ctx context.Context, pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, pressed *frontend.PickedPress, ready bool) (context.Context, context.CancelFunc) {
	least := pressed.Took(time.Now()) + pickedDecisionWait
	var silent time.Duration
	if ready {
		silent = max(pickedSilentWait, least)
	}
	return s.limitPress(ctx, pr, key, caps, pressed, silent, max(pickedVersionWait, least))
}

// limitPress is PickedPress.Limit for the copies this app opens of a title.
func (s *Server) limitPress(ctx context.Context, pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, pressed *frontend.PickedPress, silent, last time.Duration) (context.Context, context.CancelFunc) {
	source, _ := s.playback().(arrivingSource)
	return pressed.Limit(ctx, silent, last, func() (arriving, disk bool) {
		if source == nil {
			return false, false
		}
		return source.SourceArriving(pr.User, key, caps)
	})
}

// readyInstead are the other listed versions that can take over at once, Auto's first.
func (s *Server) readyInstead(ik playIdentityKey, selector string) []frontend.ReleaseVariant {
	rows := s.playIDs.issued(ik, s.now())
	var picked frontend.Release
	if offer, ok := s.issuedVersion(ik, selector); ok {
		picked = offer.Release
	}
	var broken func(frontend.Release) bool
	if health, ok := s.svc().variants.(frontend.VersionSourceHealth); ok {
		broken = func(r frontend.Release) bool { return health.VersionSourceUnavailable(ik.key, r) }
	}
	var ready []frontend.ReleaseVariant
	for _, row := range rows {
		if frontend.ReadyInstead(row, selector, picked, broken) {
			ready = append(ready, row)
		}
	}
	return ready
}
