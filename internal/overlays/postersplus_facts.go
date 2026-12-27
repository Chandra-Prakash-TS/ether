package overlays

import (
	"slices"
	"strconv"
	"strings"
)

// postersPlusSlots are PostersPlus's kinds of badge label in the order it
// takes them unless a link says otherwise, with the Ether facts that say the
// same. A kind Ether has nothing for has none.
var postersPlusSlots = []struct {
	name  string
	facts []string
}{
	{"watchlist", nil}, {"wins", []string{factAward}}, {"gg_wins", []string{factAward}}, {"festival", nil},
	{"pic_noms", []string{factNominee}}, {"metacritic", nil}, {"gg_noms", []string{factNominee}},
	{"trending", []string{factTrending}}, {"trending_broad", nil},
	{"new_release", []string{factRelease}}, {"just_added", []string{factRelease}},
	{"new_season", []string{factNewSeason, factNewEpisode}}, {"season_finale", nil},
	{"studio", nil}, {"director", []string{factLeaving, factMaker, factNetwork}}, {"cast", nil}, {"blockbuster", nil},
	{"cult", nil}, {"foreign", nil}, {"true_story", nil}, {"short_film", nil}, {"mini_series", nil}, {"binge_ready", nil},
	{"returning", []string{factNewEpisode}}, {"airing", []string{factStatus}}, {"premiere", []string{factRelease}},
	{"cancelled", []string{factStatus}}, {"ended", []string{factStatus}}, {"physical", nil}, {"streaming", nil},
	{"cinema", nil}, {"production", nil}, {"renewed", []string{factStatus}},
}

// facts reads the order of the badge's labels (sash_priority): a full list,
// or, after "default", changes to the default order. A kind with "-" before it
// is left out. PostersPlus names a director only from a list of its own, Ether
// every one it knows, so what is news about a title goes before the director.
func (m *postersPlusMapper) facts() []string {
	var order []string
	for _, slot := range postersPlusSlots {
		order = append(order, slot.name)
	}
	parts := strings.FieldsFunc(strings.ToLower(m.get("sash_priority", "default2")), func(r rune) bool { return r == ',' || r == ' ' })
	if len(parts) > 0 && !strings.HasPrefix(parts[0], "default") {
		order = nil
	}
	for _, part := range parts {
		if strings.HasPrefix(part, "default") {
			continue
		}
		slot, place, moved := strings.Cut(strings.TrimPrefix(part, "-"), "@")
		order = slices.DeleteFunc(order, func(s string) bool { return s == slot })
		if strings.HasPrefix(part, "-") {
			continue
		}
		at := len(order)
		if n, err := strconv.Atoi(place); moved && err == nil {
			at = min(max(0, n), at)
		}
		order = slices.Insert(order, at, slot)
	}
	var facts []string
	for _, name := range order {
		for _, slot := range postersPlusSlots {
			if slot.name != name {
				continue
			}
			for _, fact := range slot.facts {
				if !slices.Contains(facts, fact) {
					facts = append(facts, fact)
				}
			}
		}
	}
	return facts
}
