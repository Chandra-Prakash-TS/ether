package resolver

import (
	"context"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// KeptCopyPassed forgets every failure noted about a kept Usenet copy after a check
// found it whole: the short and the lasting memory under each of its keys, and the
// automatic blocks made for missing articles. What an owner blocked stays blocked.
func (s *Service) KeptCopyPassed(ctx context.Context, key vault.Key) error {
	// A Play before the check may still be writing its failure down.
	if err := s.flushBookkeeping(ctx); err != nil {
		return err
	}
	content := string(key)
	keys := []string{content}
	ids := []string{content}
	s.mu.RLock()
	for id, link := range s.contentByRelease {
		if link.contentID == content {
			ids = append(ids, id)
			keys = appendUniqueKey(keys, link.preFetchID)
		}
	}
	s.mu.RUnlock()
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT release_id,prefetch_id FROM resolver_content_links WHERE content_id=?`, content)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, upload string
			if err := rows.Scan(&id, &upload); err != nil {
				return err
			}
			ids = appendUniqueKey(ids, id)
			keys = appendUniqueKey(keys, upload)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_ = rows.Close()
	}
	for _, id := range ids {
		keys = appendUniqueKey(keys, id)
	}
	s.forgetFailedGrabs(ctx, keys)
	s.usenetVerdicts.Delete("", "", unscopedNZBContentID(content))
	for _, id := range ids {
		if urlKey, hash, _ := s.usenetKeysForReleaseID(id, nil); urlKey != "" {
			s.usenetVerdicts.Delete(urlKey, hash, unscopedNZBContentID(content))
		}
		if !s.blockedForMissingArticles(id, keys) {
			continue
		}
		if _, err := s.unblock(ctx, id, nil, 0); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	s.InvalidateDetailVariants()
	return nil
}

// blockedForMissingArticles reports an automatic block of id or its content for missing
// articles, where no owner blocked any of keys.
func (s *Service) blockedForMissingArticles(id string, keys []string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range keys {
		if s.bad[k].manual || s.badContent[k].manual {
			return false
		}
	}
	m, ok := s.bad[id]
	if !ok {
		m, ok = s.badContent[id]
	}
	return ok && (strings.Contains(m.reason, core.ErrArticleMissing.Error()) || strings.Contains(m.reason, "health check"))
}
