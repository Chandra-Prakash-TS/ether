package availability

import (
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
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
// update finds a server's checked copies by them, also when the server went to
// 0.4.2 before, which had looked for others.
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
			ctx, cfg, db := t.Context(), accounts[name], store.OpenTest(t)
			if got := legacySettingsPolicy(cfg); got != stamp {
				t.Fatalf("stamp %s, 0.4.1 wrote %s", got, stamp)
			}
			if name == "backfill" && !cfg.Usenet.Providers[1].Metered {
				t.Fatal("the account's setting was changed")
			}
			do := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			number := func(query string, args ...any) (n int) {
				t.Helper()
				if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			const copies = 2*stampPiece + 1
			add := func(id, policy string) {
				t.Helper()
				do(`INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,policy,state)
VALUES(?,1,'s','g','{}','','','usenet',1,1,?,'verified')`, id, policy)
			}
			for i := range copies {
				add(strconv.Itoa(i), stamp)
			}
			add("other", other)
			state := FeedUpgradeWaitingForPeers
			start := func() *Service {
				t.Helper()
				s, err := New(Deps{DB: db, Config: func() config.Config { return cfg }, Feeds: &fakeFeeds{}, Catalog: &fakeCatalog{}, Validator: &fakeValidator{}, FeedUpgradeState: func() FeedUpgradeState { return state }})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			carry := func(s *Service) {
				t.Helper()
				if ok, err := s.carryStamps(ctx); err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			s := start()
			carry(s)
			if n := number(`SELECT COUNT(*) FROM availability_releases WHERE policy=?`, stamp); n != copies {
				t.Fatalf("before the gate's update %d of %d copies have the old stamp", n, copies)
			}
			if err := MigrateFeedPolicy(ctx, db, cfg, nil); err != nil {
				t.Fatal(err)
			}
			state = FeedUpgradeComplete
			// 0.4.2 noted a stamp for Home that nothing has.
			do(`UPDATE availability_home_policy_aliases SET previous_policy='0.4.2'`)
			current := s.discoverySnapshot().policy
			// One that is broken off goes on after the next start.
			if n, err := s.carryPiece(ctx, stamp, current); err != nil || n != stampPiece {
				t.Fatalf("a piece of %d, %v", n, err)
			}
			s = start()
			carry(s)
			if n := number(`SELECT COUNT(*) FROM availability_releases WHERE policy=?`, current); n != copies {
				t.Fatalf("%d of %d copies carried over", n, copies)
			}
			if number(`SELECT COUNT(*) FROM availability_releases WHERE policy=?`, other) != 1 {
				t.Fatal("the stamp of other settings was changed")
			}
			if n := number(`SELECT COUNT(*) FROM availability_home_policy_aliases WHERE current_policy=? AND previous_policy=?`, current, stamp); n != 1 {
				t.Fatal("Home doesn't find the stamps that are still to come")
			}
			// Once per server.
			add("later", stamp)
			carry(s)
			carry(start())
			if n := number(`SELECT COUNT(*) FROM availability_releases WHERE policy=?`, stamp); n != 1 {
				t.Fatal("a finished update ran again")
			}
		})
	}
}

// What 0.4.1 has checked isn't checked again after the update.
func TestCopiesCheckedBy041StayChecked(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	filters := &projectionCatalog{fakeCatalog: x.cat}
	x.s.d.Catalog = filters
	x.f.pages = [][]core.Release{{x.release("r")}}
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if x.v.calls != 1 {
		t.Fatalf("%d checks", x.v.calls)
	}
	for _, query := range []string{
		`UPDATE availability_releases SET policy='` + legacySettingsPolicy(x.c) + `',check_scope='of 0.4.1'`,
		`DELETE FROM availability_feed_generation_upgrades`,
	} {
		if _, err := x.s.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	x.s.stampsCarried, x.s.lastVerifyPolicy, x.s.lastReviewPolicy = false, "", ""
	filters.writes = 0
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if x.v.calls != 1 {
		t.Fatalf("checked again: %d checks", x.v.calls)
	}
	if filters.writes != 1 || filters.until != x.now.Unix()+21600 {
		t.Fatalf("the filters don't know the copy: %+v", filters)
	}
}

// The gate is copied in pieces, and what it decides meanwhile counts.
func TestUpdateCopiesTheGate(t *testing.T) {
	ctx, cfg, db := t.Context(), stampedAccounts()["usenet"], store.OpenTest(t)
	usenet, torrent := settingsUsable(cfg, ""), settingsUsable(cfg, core.ProtocolTorrent)
	from := legacyGatePolicy(legacySettingsPolicy(cfg), usenet, torrent, nil, nil)
	to := computeGatePolicy(settingsPolicy(cfg), usenet, torrent, nil, nil)
	do := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const titles = 2*gatePiece + 1
	for i := range titles {
		do(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at,closed) VALUES(?,?,?,'s',5,?)`, from, i, 100+i, i%3/2)
	}
	do(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at) VALUES('other',7,1,1)`)
	do(`INSERT INTO availability_gate_policy(policy,seeded_at) VALUES(?,9)`, from)
	if err := copyGate(ctx, db, from, to); err != nil {
		t.Fatal(err)
	}
	do(`UPDATE availability_gate SET closed=1-closed,first_playable_at=3,updated_at=6 WHERE policy=? AND rating_key IN (1,2)`, from)
	do(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at) VALUES(?,?,1,'s',5)`, from, titles)
	do(`UPDATE availability_gate SET closed=1,updated_at=7 WHERE policy=? AND rating_key=1`, to) // decided by the new version
	if err := MigrateFeedPolicy(ctx, db, cfg, nil); err != nil {
		t.Fatal(err)
	}
	var same, all, seeded int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate own JOIN availability_gate copied ON copied.policy=? AND copied.rating_key=own.rating_key
 AND copied.closed=own.closed AND copied.first_playable_at=own.first_playable_at AND copied.source_id=own.source_id AND copied.updated_at=own.updated_at WHERE own.policy=?`, to, from).Scan(&same); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate WHERE policy=?`, to).Scan(&all); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate_policy WHERE policy=? AND seeded_at=9`, to).Scan(&seeded); err != nil {
		t.Fatal(err)
	}
	if same != titles || all != titles+1 || seeded != 1 {
		t.Fatalf("%d the same and one decided later, %d in all of %d, seeded %d", same, all, titles+1, seeded)
	}
}
