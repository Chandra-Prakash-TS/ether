package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	stampPiece = 200                   // copies one short transaction moves
	stampRest  = 20 * time.Millisecond // least pause after it, or as long as it took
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
	if legacySettingsPolicy(s.cfg()) != previous {
		return false, nil // the settings changed between the two
	}
	// Home reads both stamps meanwhile.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO availability_home_policy_aliases(current_policy,previous_policy) VALUES(?,?)
ON CONFLICT(current_policy) DO UPDATE SET previous_policy=excluded.previous_policy`, current, previous); err != nil {
		return false, err
	}
	for {
		started := time.Now()
		n, err := s.carryPiece(ctx, previous, current)
		if err != nil {
			return false, err
		}
		if n == 0 {
			break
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

func (s *Service) carryPiece(ctx context.Context, previous, current string) (int64, error) {
	free := ""
	if store.DialectOf(s.db) == store.Postgres {
		free = " FOR UPDATE SKIP LOCKED" // what a play writes now gets today's stamp there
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
