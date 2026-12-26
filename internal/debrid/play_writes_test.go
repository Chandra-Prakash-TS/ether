package debrid

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// While an index that is built holds the database's only writer, a Play goes on with what it
// has learned about a copy: that it is sound, what the account answered, and that an item is
// gone. All of it counts at once and is stored in the end, and what was learned last wins.
func TestPlayDoesNotWaitToStoreWhatItLearned(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(config.Debrid{}, Options{DB: db})
	defer s.Close()
	s.SetVault(v)
	const sound, broken = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for _, hash := range []string{sound, broken} {
		if _, err := v.Put(ctx, vault.TorrentRecord(core.Release{Name: "Film 2020 1080p", InfoHash: hash, IndexerID: "indexer"}, []vault.TorrentFile{{Path: "film.mkv", Size: 1 << 30}}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, torrentVerdictInsert+`('rd',?,'item',1,1)`, sound); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	pace := &accountPacer{identity: "account", now: time.Now, answers: s.opts.ProviderOptions.paces.answers}
	pace.writeAnswer(ctx, answerKey{hash: sound}, learnedAnswer{verdict: answerCold}, now)

	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	s.recordVaultCheck(ctx, Payload{InfoHash: sound}, true, nil)
	s.recordVaultCheck(ctx, Payload{InfoHash: broken}, true, nil)
	s.recordVaultCheck(ctx, Payload{InfoHash: broken}, false, io.ErrUnexpectedEOF)
	pace.writeAnswer(ctx, answerKey{hash: sound}, learnedAnswer{verdict: answerCached, torrentID: "item"}, now)
	s.forgetTorrentID(ctx, "rd", sound, "item")
	if a := pace.answer(ctx, answerKey{hash: sound}, now); a.verdict != answerCached {
		t.Errorf("the account's answer is %q for the next Play", a.verdict)
	}
	if a := pace.hashAnswers(ctx, []string{sound}, now)[sound]; a.verdict != answerCached {
		t.Errorf("the account's answer is %q for a list", a.verdict)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	s.verdictWriter.wait(ctx)

	for hash, want := range map[string]vault.Health{sound: vault.HealthOK, broken: vault.HealthIncomplete} {
		if entry, err := v.Entry(ctx, vault.TorrentKey(hash)); err != nil || entry.Health != want {
			t.Errorf("health of %s stored as %d, %v, want %d", hash[:1], entry.Health, err, want)
		}
	}
	var verdict, item string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT verdict FROM debrid_answers),(SELECT torrent_id FROM debrid_torrents)`).Scan(&verdict, &item); err != nil || verdict != string(answerCached) || item != "" {
		t.Errorf("stored answer %q and item %q, %v", verdict, item, err)
	}
}

func (w *verdictWriter) wait(ctx context.Context) {
	w.mu.Lock()
	done, running := w.done, w.running
	w.mu.Unlock()
	if running {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}
