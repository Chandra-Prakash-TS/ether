package debrid

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// A request that should be long ends at a piece that is already here. It used not to be
// sent at all, so the pieces before that one stayed a hole until the player stood at them.
func TestReadAheadFetchesUpToAStoredPiece(t *testing.T) {
	r := newEngineRig(t, 256*testBlock, -1)
	if err := r.eng.Prefetch(t.Context(), r.rel.ID, r.pl, 103*testBlock, testBlock); err != nil {
		t.Fatal(err)
	}
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	f := src.(*httpSource).f
	ctx := context.WithValue(f.ctx, refillBatchKey{}, int64(8))
	fl, started := f.startRun(ctx, 100, 8, fetchReadAhead, false)
	if !started {
		t.Fatal("nothing was asked for")
	}
	<-fl.done
	if want := fmt.Sprintf("bytes=%d-%d", 100*testBlock, 103*testBlock-1); fl.err != nil || !slices.Contains(mediaRanges(r.media), want) {
		t.Fatalf("asked for %v (%v), want %s", mediaRanges(r.media), fl.err, want)
	}
}
