package overlays

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

// Whatever a title is called, and wherever a design puts them, the logo or
// title, the badge and the details line keep clear of each other.
func TestWideCardPartsNeverOverlap(t *testing.T) {
	s := New(nil, Options{})
	art := image.NewRGBA(image.Rect(0, 0, 1000, 563))
	draw.Draw(art, art.Bounds(), image.NewUniform(color.NRGBA{120, 60, 40, 255}), image.Point{}, draw.Src)
	wide := image.NewRGBA(image.Rect(0, 0, 900, 90))
	draw.Draw(wide, wide.Bounds(), image.White, image.Point{}, draw.Src)
	tall := image.NewRGBA(image.Rect(0, 0, 300, 300))
	draw.Draw(tall, tall.Bounds(), image.White, image.Point{}, draw.Src)
	contents := map[string]wideContent{
		"wide logo":  {logo: wide, label: "Emmy Nominee", genre: "Action & Adventure", year: 2022, score: 83},
		"tall logo":  {logo: tall, label: "New Season", genre: "Documentary", year: 2022, score: 100},
		"long title": {title: "The Extraordinary Voyage of the Celestial Wanderer and Her Companions", label: "Leaving December 31", genre: "Wissenschaft & Fantasy", year: 1999, score: 7},
		"one word":   {title: "Donaudampfschifffahrtsgesellschaftskapitän", genre: "Krimi", year: 2020},
	}
	for _, logo := range []string{"", "center", "right", "top-left", "top-center", "top-right"} {
		for _, badge := range []string{"", "top-right", "bottom-left", "bottom-right", "by the logo"} {
			for _, details := range []string{"", "bottom-left", "bottom-center", "bottom-right", "top-left", "top-right"} {
				for name, c := range contents {
					set := landscapelook.Settings{BadgeAnchor: badge, BadgeByLogo: badge == "by the logo", DetailsPos: details, LogoScale: 1.5, DetailsScale: 1.4}
					set.LogoAnchor, set.LogoTop = strings.CutPrefix(logo, "top-")
					l, err := s.planWideLook(art, set, c, nil)
					if err != nil {
						t.Fatal(err)
					}
					at := fmt.Sprintf("%s, logo %q, badge %q, details %q", name, logo, badge, details)
					parts := map[string]image.Rectangle{"logo": l.logoRect, "badge": l.badgeRect, "details": l.partsRect}
					for a, r := range parts {
						if !r.In(art.Bounds()) {
							t.Errorf("%s: %s %v leaves the card", at, a, r)
						}
						for b, q := range parts {
							if a < b && r.Overlaps(q) {
								t.Errorf("%s: %s %v is on %s %v", at, a, r, b, q)
							}
						}
					}
				}
			}
		}
	}
}

func TestPosterGenreIsTheTellingOneInAShortForm(t *testing.T) {
	for want, genres := range map[string][]string{
		"Sci-Fi":  {"Action & Adventure", "Drama", "Sci-Fi & Fantasy"},
		"Action":  {"Drama", "Action & Adventure"},
		"Horror":  {"Comedy", "Horror"},
		"Rom-Com": {"Romance", "Comedy"},
		"Anime":   {"Shounen", "Anime"},
	} {
		if got := posterGenre(genres); got != want {
			t.Errorf("posterGenre(%v) = %q, want %q", genres, got, want)
		}
	}
}

type logoSource struct {
	data  map[string][]byte
	asked []string
}

func (l *logoSource) Get(_ context.Context, path string, _ int) ([]byte, string, error) {
	l.asked = append(l.asked, path)
	if data, ok := l.data[path]; ok {
		return data, "image/png", nil
	}
	return nil, "", core.ErrNotFound
}

// A title that was only ever listed has no logo on record. Its card shows the
// one that came with its artwork, and the source is asked once for both.
func TestClearlogoComesWithTheArtworkWhenNoneIsOnRecord(t *testing.T) {
	images := &logoSource{data: map[string][]byte{"/right.png": makeTestLogoPNG(t, 300, 90)}}
	asked := 0
	s := New(nil, Options{Images: images, Variants: func(context.Context, *core.Title, string) (Artwork, error) {
		asked++
		return Artwork{
			Backdrops: []Variant{{Path: "/plain.png"}},
			Logos:     []Variant{{Path: "/other.png", Language: "ja"}, {Path: "/right.svg", Language: "en"}},
		}, nil
	}})
	cfg := Settings{ArtworkMode: ArtworkModeTextless, Layers: &DesignLayers{Logo: &LogoBox{}}}
	for name, title := range map[string]*core.Title{
		"none on record":    {Type: core.TypeShow, Title: "Andor"},
		"the one on record": {Type: core.TypeShow, Title: "Andor", LogoPath: "/gone.png"},
	} {
		asked = 0
		art := s.resolveArtwork(context.Background(), nil, title, cfg, "en", true, artworkTargetLandscape)
		if len(s.loadClearlogo(context.Background(), title, art.Logos, "en", 1000)) == 0 {
			t.Errorf("%s: no logo, read %s", name, strings.Join(images.asked, ", "))
		}
		if asked != 1 {
			t.Errorf("%s: asked the source %d times", name, asked)
		}
	}
}
