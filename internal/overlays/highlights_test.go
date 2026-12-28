package overlays

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
)

// The badge shows the first fact, in the design's order, that is true of the
// title. A page's facts are read at once.
func TestBadgeTakesTheFirstTrueFact(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	dune := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Dune", Released: now.AddDate(0, 0, -9)}
	runner := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Blade Runner 2049", Released: now.AddDate(-9, 0, 0)}
	andor := core.Title{Key: core.ShowKey(3), Type: core.TypeShow, Title: "Andor", Status: "Ended", Released: now.AddDate(-4, 0, 0)}
	quiet := core.Title{Key: core.ShowKey(4), Type: core.TypeShow, Title: "Quiet", Status: "Ended", PosterBrand: &core.PosterBrand{Name: "HBO"}, Released: now.AddDate(-4, 0, 0)}
	reads := 0
	s := New(nil, Options{
		Now: func() time.Time { return now },
		Highlights: func(_ context.Context, titles []core.Title) map[core.RatingKey]Highlight {
			reads++
			return map[core.RatingKey]Highlight{
				dune.Key:   {TrendRank: 3, Maker: "Denis Villeneuve"},
				runner.Key: {Maker: "Denis Villeneuve"},
				andor.Key:  {Maker: "Tony Gilroy", Award: "emmy_nominee"},
			}
		},
	})
	cfg := normalizeSettings(Settings{
		Enabled: true, Status: true, RibbonShape: RibbonShapeNotch, RibbonTrigger: RibbonTriggerAutomatic,
		Layers: &DesignLayers{Facts: highlightFacts},
		Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{Badge: "on", BadgeFacts: []string{"maker", "network"}}},
	})
	ctx := s.withHighlights(context.Background(), cfg, []core.Title{dune, runner, andor, quiet})
	label := func(cfg Settings, title core.Title, lang string) string {
		got := s.presentation(ctx, nil, &title, cfg, lang).Elements.StatusLabels
		if len(got) != 1 {
			t.Fatalf("%s: labels %q", title.Title, got)
		}
		return got[0]
	}
	for _, tc := range []struct {
		title            core.Title
		lang, tall, wide string
	}{
		{dune, "en", "#3 Today", "D. Villeneuve"},
		{dune, "de", "Heute Platz 3", "D. Villeneuve"},
		{runner, "en", "D. Villeneuve", "D. Villeneuve"},
		{andor, "en", "Emmy Nominee", "Tony Gilroy"},
		{quiet, "en", "HBO", "HBO"},
	} {
		if got := label(cfg, tc.title, tc.lang); got != tc.tall {
			t.Errorf("%s poster in %s: %q, want %q", tc.title.Title, tc.lang, got, tc.tall)
		}
		if got := label(cfg.forLandscape(), tc.title, tc.lang); got != tc.wide {
			t.Errorf("%s wide card in %s: %q, want %q", tc.title.Title, tc.lang, got, tc.wide)
		}
	}
	if reads != 1 {
		t.Errorf("a page of titles was read %d times", reads)
	}

	// A ribbon without such a list stays with new and leaving titles.
	plain := cfg
	plain.Layers = nil
	if got := label(plain, dune, "en"); got != "New Release" {
		t.Errorf("automatic ribbon: %q", got)
	}
}

func TestShortNameFitsABadge(t *testing.T) {
	for name, want := range map[string]string{
		"Denis Villeneuve":     "D. Villeneuve",
		"Guillermo del Toro":   "G. del Toro",
		"Christopher Nolan":    "C. Nolan",
		"Robert Downey Jr.":    "R. Downey Jr.",
		"Bong Joon Ho":         "Bong Joon Ho",
		"Greta Gerwig":         "Greta Gerwig",
		"Francis Ford Coppola": "F. Coppola",
		"Андрей Звягинцев Петров": "Андрей Звягинцев Петров",
		"Prince": "Prince",
	} {
		if got := shortName(name); got != want {
			t.Errorf("shortName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestPosterAwardDemandFollowsTheCardDesign(t *testing.T) {
	db := store.OpenTest(t)
	r := ratings.New(db, ratings.Options{})
	if err := r.SaveSettings(t.Context(), ratings.Settings{Enabled: true, Provider: "omdb", APIKey: "k", CacheHours: 168}); err != nil {
		t.Fatal(err)
	}
	s := New(db, Options{Ratings: r})
	defer s.Close()
	title := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, IDs: core.IDs{IMDB: "tt0000001"}}
	design := Settings{
		Enabled: true, Status: true, RibbonShape: RibbonShapeNotch, RibbonTrigger: RibbonTriggerAutomatic,
		Layers: &DesignLayers{Facts: []string{factMaker}},
		Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{Badge: "on", BadgeFacts: []string{factNominee}}},
	}
	ctx := context.WithValue(t.Context(), previewSettingsKey{}, design)
	ctx, err := s.WithTitlePage(ctx, nil, []core.Title{title})
	if err != nil {
		t.Fatal(err)
	}
	if s.NeedsPosterRating(ctx, &title) || s.NeedsPosterAward(ctx, &title, false) || !s.NeedsPosterAward(ctx, &title, true) {
		t.Fatal("only the wide card has an award layer, and neither card shows scores")
	}
}
