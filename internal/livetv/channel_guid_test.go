package livetv

import (
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// A channel is found by its identity as soon as it is saved, and no longer once it is
// switched off or gone. Asking again reads no channel anew.
func TestChannelsAreFoundByTheirIdentity(t *testing.T) {
	s := testService(t, Options{})
	guid := func(id string) string {
		t.Helper()
		g, err := ids.StringGUID(ids.Channel, id)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	save := func(id string, enabled bool) {
		t.Helper()
		if _, err := s.SaveChannel(t.Context(), Channel{ID: id, Name: id, Number: "1", Kind: "iptv", Enabled: enabled, StreamURL: "https://example.invalid/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	find := func(id string) bool {
		t.Helper()
		c, found, more, err := s.ChannelByGUID(t.Context(), guid(id))
		if err != nil || more || found && c.ID != id {
			t.Fatalf("%s: %q, %t, %t, %v", id, c.ID, found, more, err)
		}
		return found
	}
	if find("one") {
		t.Error("a channel that isn't there is found")
	}
	for i := range 5 {
		save(fmt.Sprint("channel-", i), i != 3)
	}
	save("one", true)
	if !find("one") || !find("channel-4") || find("channel-3") {
		t.Error("the channels that are on aren't those that are found")
	}
	before := s.guids.Load()
	if got, err := s.GuideChannelIDsByGUID(t.Context(), []string{guid("channel-4"), guid("channel-3"), guid("nobody"), "x", guid("one")}); err != nil || !slices.Equal(got, []string{"channel-4", "one"}) {
		t.Errorf("a guide's channels: %v, %v", got, err)
	}
	if s.guids.Load() != before {
		t.Error("the same lineup was worked out again")
	}
	save("one", false)
	if find("one") {
		t.Error("a channel that was switched off is still found")
	}
	save("channel-3", true)
	if !find("channel-3") {
		t.Error("a channel that was switched on isn't found")
	}
	// Two with one identity are none.
	index := *s.guids.Load()
	n, _ := guidNumber(guid("channel-4"))
	index.at[n] = -1
	if id, more := index.find(guid("channel-4")); id != "" || !more {
		t.Errorf("an ambiguous identity is %q, %t", id, more)
	}
}
