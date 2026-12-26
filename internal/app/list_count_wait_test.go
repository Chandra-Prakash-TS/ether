package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/itemtotal"
	"github.com/braedonsaunders/ether/internal/store"
)

// The owner's first page in Infuse can wait long for the number of a list. Meanwhile it
// keeps no place that somebody else needs, nor one that the owner's next list needs.
func TestAPageThatWaitsForItsNumberKeepsNobodyWaiting(t *testing.T) {
	for name, serve := range map[string]func(*testing.T, http.Handler) http.Handler{
		"PostgreSQL": func(_ *testing.T, page http.Handler) http.Handler {
			return catalogueDeadline("jellyfin", page, semaphore.NewWeighted(store.PostgresCatalogueCapacity), nil, nil, nil,
				semaphore.NewWeighted(store.PostgresCatalogueCapacity-1))
		},
		"SQLite, two places": func(t *testing.T, page http.Handler) http.Handler {
			db := store.OpenTest(t)
			return catalogueDeadline("jellyfin", page, nil, semaphore.NewWeighted(2), semaphore.NewWeighted(1), store.NewCatalogueReadGate(db, db))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var totals itemtotal.Kept
				h := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					viewer := int64(2)
					list := r.URL.Query().Get("uncounted")
					if list != "" {
						viewer = 1
					}
					frontend.ServeCatalogueViewer(w, r, viewer, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if list != "" {
							totals.Exact(core.WithFirstPageItemTotal(r.Context()), list, "one", true, func(context.Context) (int, error) {
								time.Sleep(time.Minute)
								return 7000, nil
							})
						}
						if frontend.BeginCataloguePageAssembly(r.Context()) != nil {
							t.Error("no place to make the page")
						}
						_, _ = w.Write([]byte("whole"))
					}))
				}))
				var asked sync.WaitGroup
				ask := func(path string, longest time.Duration) {
					asked.Go(func() {
						begun, rec := time.Now(), httptest.NewRecorder()
						h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
						if waited := time.Since(begun); rec.Code != http.StatusOK || rec.Body.String() != "whole" || waited > longest {
							t.Errorf("%s: %d after %v, want the page after %v at most", path, rec.Code, waited, longest)
						}
					})
				}
				for _, list := range []string{"films", "series", "drama"} {
					ask("/jellyfin/Items?uncounted="+list, 10*time.Second)
				}
				synctest.Wait()
				for _, path := range []string{"/jellyfin/Items?a", "/jellyfin/Items?b", "/jellyfin/Items/Latest", "/jellyfin/Users/2/Views"} {
					ask(path, 0)
				}
				asked.Wait()
				time.Sleep(5 * time.Minute) // until the counts have ended
			})
		})
	}
}
