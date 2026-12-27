package ratings

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Awards a rating provider's answer can name, the leading one first.
const (
	AwardOscarWinner  = "oscar_winner"
	AwardEmmyWinner   = "emmy_winner"
	AwardGlobeWinner  = "globe_winner"
	AwardOscarNominee = "oscar_nominee"
	AwardEmmyNominee  = "emmy_nominee"
	AwardGlobeNominee = "globe_nominee"
)

var awardRank = []string{AwardOscarWinner, AwardEmmyWinner, AwardGlobeWinner, AwardOscarNominee, AwardEmmyNominee, AwardGlobeNominee}

// omdbAwards matches how OMDb opens its line on the title's leading award:
// "Won 6 Oscars. 175 wins & ...", "Nominated for 8 Primetime Emmys. ...".
var omdbAwards = regexp.MustCompile(`(?i)\b(won|nominated for) \d+ (oscar|primetime emmy|golden globe)s?\b`)

func omdbAward(data []byte) string {
	var response struct{ Awards string }
	if json.Unmarshal(data, &response) != nil {
		return ""
	}
	m := omdbAwards.FindStringSubmatch(response.Awards)
	if m == nil {
		return ""
	}
	name := map[string]string{"oscar": "oscar", "primetime emmy": "emmy", "golden globe": "globe"}[strings.ToLower(m[2])]
	if strings.EqualFold(m[1], "won") {
		return name + "_winner"
	}
	return name + "_nominee"
}

// mdblistAwardKeywords are MDBList's keywords for the awards.
var mdblistAwardKeywords = map[string]string{
	"oscar-winner": AwardOscarWinner, "best-picture-winner": AwardOscarWinner,
	"oscar-nominee": AwardOscarNominee, "best-picture-nominee": AwardOscarNominee,
	"emmy-winner": AwardEmmyWinner, "primetime-emmy-winner": AwardEmmyWinner,
	"emmy-nominee": AwardEmmyNominee, "primetime-emmy-nominee": AwardEmmyNominee,
	"golden-globe-winner": AwardGlobeWinner, "golden-globe-nominee": AwardGlobeNominee,
}

func mdblistAward(data []byte) string {
	var response struct {
		Keywords []json.RawMessage `json:"keywords"`
	}
	if json.Unmarshal(data, &response) != nil {
		return ""
	}
	best := len(awardRank)
	for _, name := range mdblistKeywords(response.Keywords) {
		if i := slices.Index(awardRank, mdblistAwardKeywords[name]); i >= 0 {
			best = min(best, i)
		}
	}
	if best == len(awardRank) {
		return ""
	}
	return awardRank[best]
}

// Awards returns the leading award of each title whose ratings are cached. It
// asks no provider.
func (s *Service) Awards(ctx context.Context, titles []core.Title) map[core.RatingKey]string {
	if s == nil || s.db == nil || len(titles) == 0 {
		return nil
	}
	ctx = s.WithPage(ctx, titles)
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled {
		return nil
	}
	page, _ := ctx.Value(pageSnapshotKey{s}).(pageSnapshot)
	out := map[core.RatingKey]string{}
	for i := range titles {
		row := page.rows[titles[i].Key]
		if row.entry.Award != "" && row.servable(cfg, sourceOf(&titles[i]), s.o.Now()) {
			out[titles[i].Key] = row.entry.Award
		}
	}
	return out
}
