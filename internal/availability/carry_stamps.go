package availability

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	stampPiece = 200                   // copies one short transaction moves
	stampRest  = 20 * time.Millisecond // least pause after it, or as long as it took

	stampSources = 10 * time.Minute // checks wait this long for an add-on after a start
)

// carryStamps gives the copies that 0.4.1 checked the stamp of today, once per
// server, so that they still count as checked. It has a mark of its own: a server
// that went to 0.4.2 or 0.4.3 before gets it too. A play finds its turn between two
// pieces, and one that was broken off goes on where it stopped. It reports whether
// checks may ask by stamp now.
func (s *Service) carryStamps(ctx context.Context) (bool, error) {
	if s.stampsCarried || s.feedUpgradeState() != FeedUpgradeComplete {
		return true, nil // before the update of the gate the checks go by 0.4.1's stamp
	}
	done, err := hasFeedUpgradeMarker(ctx, s.db, store.AvailabilityStampsVersion)
	if err != nil || done {
		s.stampsCarried = done
		return done, err
	}
	previous := legacySettingsPolicy(s.cfg())
	current := s.discoverySnapshot().policy
	if saved, err := s.savedStamp(ctx); err != nil || saved != current {
		// An add-on isn't there yet, or the settings are being changed: today's stamp
		// is another one then. The checks wait for it, but not for good.
		if s.stampsWait.IsZero() {
			s.stampsWait = s.now().Add(stampSources)
			s.log.Info("checks of saved releases wait for a source", "error", err)
		}
		return !s.now().Before(s.stampsWait), nil
	}
	// Home reads both stamps meanwhile.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO availability_home_policy_aliases(current_policy,previous_policy) VALUES(?,?)
ON CONFLICT(current_policy) DO UPDATE SET previous_policy=excluded.previous_policy`, current, previous); err != nil {
		return false, err
	}
	for wait := false; ; {
		started := time.Now()
		n, err := s.carryPiece(ctx, previous, current, wait)
		if err != nil {
			return false, err
		}
		if n == 0 {
			if wait {
				break
			}
			wait = true // what a play held just now
			continue
		}
		if err := restAfter(ctx, started); err != nil {
			return false, err
		}
	}
	// What the filters read holds for hours only. It is written anew from the copies.
	s.backfillConsoleEvidence(ctx)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO availability_feed_generation_upgrades(version) VALUES(?) ON CONFLICT(version) DO NOTHING`, store.AvailabilityStampsVersion); err != nil {
		return false, err
	}
	s.stampsCarried = true
	return true, nil
}

// savedStamp is today's stamp by the settings and sources as they are saved.
func (s *Service) savedStamp(ctx context.Context) (string, error) {
	if s.d.SavedFeeds == nil {
		return s.discoverySnapshot().policy, nil
	}
	feeds, err := s.d.SavedFeeds(ctx)
	if err != nil {
		return "", err
	}
	_, current := gatesOf(s.cfg(), feeds)
	return current, nil
}

// checkInput is what a pass of checks goes by. Never by today's stamp before the copies
// have it, or each of them would be due again; the update can end within a cycle.
func (s *Service) checkInput(ctx context.Context) (discoverySnapshot, bool, error) {
	input := s.discoverySnapshot()
	if s.stampsCarried || !strings.HasPrefix(input.policy, store.AvailabilityPolicyPrefix) {
		return input, true, nil
	}
	if ok, err := s.carryStamps(ctx); !ok {
		return input, false, err
	}
	return s.discoverySnapshot(), true, nil
}

// carryPiece leaves out what is locked unless it may wait for it.
func (s *Service) carryPiece(ctx context.Context, previous, current string, wait bool) (int64, error) {
	free := ""
	if store.DialectOf(s.db) == store.Postgres {
		if free = " FOR UPDATE"; !wait {
			free += " SKIP LOCKED"
		}
	}
	res, err := s.db.ExecContext(ctx, `WITH piece AS MATERIALIZED (SELECT id,rating_key,source_id FROM availability_releases WHERE policy=? LIMIT ?`+free+`)
UPDATE availability_releases SET policy=? WHERE (id,rating_key,source_id) IN (SELECT id,rating_key,source_id FROM piece)`, previous, stampPiece, current)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// restAfter leaves the database to others for as long as the piece took.
func restAfter(ctx context.Context, started time.Time) error {
	timer := time.NewTimer(max(stampRest, time.Since(started)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
