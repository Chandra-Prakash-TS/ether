package debrid

import (
	"context"
	"database/sql"
	"errors"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.RegisterAfter("debrid", "vault")
	// An account with a completed cache check is existing positive evidence.
	// A pending account item is incomplete. An absent item alone is inconclusive.
	// The health is backfilled after the server listens, in chunks of
	// releases, once its index is built. A release not reached yet keeps
	// the unknown health v0.4.1 gave it.
	store.Register("debrid", 9, store.BackfillPending(vaultHealthBackfill))
	store.Register(vaultHealthIndex, 1, `CREATE INDEX IF NOT EXISTS debrid_torrents_vault_health ON debrid_torrents(info_hash, cached DESC, checked_at DESC) WHERE checked_at>0;`)
	store.RegisterAfter(vaultHealthIndex, "debrid")
	chunk := func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "vault_releases", "", "key", cursor, vaultHealthRows)
		if err != nil {
			return "", false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE vault_releases SET health=CASE WHEN EXISTS (
 SELECT 1 FROM debrid_torrents WHERE info_hash=substr(vault_releases.key,4) AND cached=1 AND checked_at>0
) THEN 1 ELSE 3 END,
health_at=(SELECT MAX(checked_at) FROM debrid_torrents WHERE info_hash=substr(vault_releases.key,4)
 AND checked_at>0 AND (cached=1 OR torrent_id<>''))
WHERE `+r.Where+` AND kind='torrent' AND dead=0 AND health=0 AND EXISTS (
 SELECT 1 FROM debrid_torrents WHERE info_hash=substr(vault_releases.key,4)
 AND checked_at>0 AND (cached=1 OR torrent_id<>'')
)`, r.Args...)
		return r.Next, r.Last, err
	}
	store.RegisterBackfill(vaultHealthBackfill, "debrid", 9, chunk, chunk)
	store.RegisterAfter(vaultHealthBackfill, vaultHealthIndex)
}

const (
	vaultHealthBackfill = "debrid_vault_health_backfill"
	vaultHealthIndex    = "debrid_vault_health_index"
	// vaultHealthRows is the most releases one chunk covers.
	vaultHealthRows = 1000
)

func (s *Service) recordVaultCheck(ctx context.Context, p Payload, ok bool, err error) {
	if s.vault == nil || p.InfoHash == "" {
		return
	}
	var health vault.Health
	switch {
	case ok && err == nil:
		health = vault.HealthOK
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		health = vault.HealthIncomplete
	case errors.Is(err, core.ErrReleaseRejected), errors.Is(err, ErrBlockedFile):
		health = vault.HealthFailed
	default:
		return
	}
	key := vault.TorrentKey(p.InfoHash)
	write := func(ctx context.Context) {
		observed, err := s.vault.Entry(ctx, key)
		if errors.Is(err, vault.ErrNotFound) {
			return // it isn't kept
		}
		_ = s.writeSoon(ctx, "health/"+string(key), func(ctx context.Context) error {
			// The copy can have been played since, and that says more than this check.
			if now, err := s.vault.Entry(ctx, key); err == nil && (now.Health != observed.Health || !now.HealthAt.Equal(observed.HealthAt)) {
				return nil
			}
			if err := s.vault.MarkHealth(ctx, key, health); !errors.Is(err, vault.ErrNotFound) {
				return err
			}
			return nil
		})
	}
	// Update an existing descriptor even if this release loses selection.
	// The staged copy also covers a descriptor that is saved later.
	StagePlayVault(ctx, p.InfoHash, "health", write)
	write(ctx)
}
