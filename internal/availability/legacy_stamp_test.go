package availability

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func stampedAccounts() map[string]config.Config {
	usenet := config.UsenetProvider{ID: "a", Name: "A", Host: "news.example", Port: 563, TLS: true, Username: "u", Password: `p,"metered":false,`, Connections: 20, Enabled: true}
	backfill := config.UsenetProvider{ID: "b", Name: "B", Host: "block.example", Port: 563, Username: "u", Password: "p", Connections: 5, Priority: 1, Backfill: true, Enabled: true}
	backfill.Metered = true // set by the update
	debrid := config.Debrid{Providers: []config.DebridProvider{{ID: "d", Name: "D", Kind: "realdebrid", APIKey: "k", Enabled: true}}, CachedOnly: true}
	quality := config.Quality{Default: "standard"}
	indexers := []config.Indexer{{ID: "i", Name: "I", URL: "https://indexer.example", APIKey: "k", Enabled: true}}
	return map[string]config.Config{
		"none":     {Quality: quality, Indexers: indexers},
		"debrid":   {Quality: quality, Indexers: indexers, Debrid: debrid},
		"usenet":   {Quality: quality, Indexers: indexers, Usenet: config.Usenet{Providers: []config.UsenetProvider{usenet}}},
		"backfill": {Quality: quality, Indexers: indexers, Usenet: config.Usenet{Providers: []config.UsenetProvider{usenet, backfill}}},
	}
}

// The fixed stamps were written by 0.4.1's own code for these settings. The
// update finds a server's checked copies by them.
func TestUpdateFindsTheStampsOf041(t *testing.T) {
	const other = "a stamp of other settings"
	accounts := stampedAccounts()
	for name, stamp := range map[string]string{
		"none":     "5d9398419ebc36cb0e667ddd05cf32e17718483c7e3efe59f7533756a5a6e45e",
		"debrid":   "bd5434d287da5be935a7b218d298046eaa97897340a46949091a55d1ac491cd9",
		"usenet":   "49416c8a560bd5eeaad29f45551a66e924b2e8871755cd2d913c8de18c177d7b",
		"backfill": "ea13eeed27629a8f788170b56370c8e2ecc991814896e3abaa3b63c3d0b290d5",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := accounts[name]
			if got := legacySettingsPolicy(cfg); got != stamp {
				t.Fatalf("stamp %s, 0.4.1 wrote %s", got, stamp)
			}
			if name == "backfill" && !cfg.Usenet.Providers[1].Metered {
				t.Fatal("the account's setting was changed")
			}
			db := store.OpenTest(t)
			add := func(id, policy string) {
				if _, err := db.ExecContext(t.Context(), `INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,policy,state)
VALUES(?,1,'s','g','{}','','','usenet',1,1,?,'verified')`, id, policy); err != nil {
					t.Fatal(err)
				}
			}
			policy := func(id string) (got string) {
				if err := db.QueryRowContext(t.Context(), `SELECT policy FROM availability_releases WHERE id=?`, id).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			add("checked", stamp)
			add("other", other)
			if err := MigrateFeedPolicy(t.Context(), db, cfg, nil); err != nil {
				t.Fatal(err)
			}
			if got := policy("checked"); got == stamp || got == "" || policy("other") != other {
				t.Fatalf("after the update: %q, other settings' %q", got, policy("other"))
			}
			// Once done, the update leaves every stamp alone.
			add("later", stamp)
			if err := MigrateFeedPolicy(t.Context(), db, cfg, nil); err != nil {
				t.Fatal(err)
			}
			if got := policy("later"); got != stamp {
				t.Fatalf("a finished update ran again: %q", got)
			}
		})
	}
}
