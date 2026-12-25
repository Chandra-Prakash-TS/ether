package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// everyRating is each rating of the tables with and without its country, plain
// ages, and what sources send besides.
func everyRating() []string {
	seen := map[string]bool{}
	var out []string
	add := func(rating string) {
		if !seen[rating] {
			seen[rating] = true
			out = append(out, rating)
		}
	}
	for level := contentrating.Unrated; level <= contentrating.Adult; level++ {
		for _, label := range slices.Concat(contentrating.Equivalents(level), contentrating.OverrideLabelsForLevel(level)) {
			add(label)
			if _, bare, ok := strings.Cut(label, "/"); ok {
				add(bare)
				add("us/" + bare)
			}
		}
	}
	for age := range 22 {
		for _, form := range []string{"%d", "%d+", "+%d", "de/%d", "us/%d"} {
			add(fmt.Sprintf(form, age))
		}
	}
	for _, odd := range []string{"", " ", "NR", "Unrated", "not rated", "N/A", "?", "Rated R", "XXX", "PH X", "U/A 16+", "us/R", "us/NC-17", "us-ca/R", "xx/18", "zz/unknown", "/18", "18/", "PG 13", "TV_MA", "R+"} {
		add(odd)
	}
	for _, rating := range slices.Clone(out) {
		add(strings.ToLower(rating))
		add(strings.ToUpper(rating))
		add(" " + rating + " ")
	}
	return out
}

// What a share says about ratings is decided twice: in SQL for a page, a total
// or a picture wall, and in Go for one title. Both have to say the same about
// every rating, for films and for series, whatever level is stored with it.
func TestShareRatingsAreOneRuleInSQLAndGo(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	share := safety.PlexShare{}
	policy, err := safety.New(ctx, c.db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetPlexShare(func(*core.User) safety.PlexShare { return share })
	ratings := everyRating()
	var titles []core.Title
	for i, rating := range ratings {
		for n, enforced := range []string{"", "PG", "NC-17"} {
			// A source may give the level beside a rating. Ether stores no pair
			// that contradicts itself.
			if level := contentrating.EnforceLevelOf(rating); enforced != "" && level != contentrating.Unrated && level != contentrating.EnforceLevelOf(enforced) {
				continue
			}
			id := int64(1000 + i*3 + n)
			title := core.Title{Title: "Title", Released: c.now().Add(-240 * time.Hour), ContentRating: rating, EnforcementRating: enforced, ContentRatingSource: "mdblist"}
			title.Key, title.Type = core.MovieKey(id), core.TypeMovie
			titles = append(titles, title)
			title.Key, title.Type = core.ShowKey(id), core.TypeShow
			titles = append(titles, title)
		}
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// What the catalogue hands to the check in Go, as every reader gets it.
	stored := make([]*core.Title, len(titles))
	for i := range titles {
		if stored[i], err = c.CachedTitle(ctx, titles[i].Key); err != nil {
			t.Fatal(err)
		}
	}
	var specs []string
	for _, value := range []string{"G", "PG", "PG-13", "R", "NC-17", "TV-Y", "TV-Y7", "TV-G", "TV-PG", "TV-14", "TV-MA", "NR", "None", "18", "de/18", "gb/15", "R%2CNC-17", "TV-MA%2CNC-17", "TV-MA%2CNC-17%2CR%2CX%2CNR", "G%2CPG%2CPG-13"} {
		specs = append(specs, "contentRating!="+value, "contentRating="+value)
	}
	for _, spec := range specs {
		share = safety.PlexShare{FilterMovies: spec, FilterTelevision: spec}
		viewer := &core.User{ID: int64(len(spec))*1000 + 7}
		policy.SetPlexShare(func(*core.User) safety.PlexShare { return share })
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			f := policy.BrowseShareFilter(viewer, typ)
			f.Type = typ
			where, args, err := c.browseWhere(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			inSQL := map[core.RatingKey]bool{}
			rows, err := c.db.QueryContext(ctx, "SELECT t.key FROM catalog_titles t WHERE "+where, args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var key core.RatingKey
				if err := rows.Scan(&key); err != nil {
					t.Fatal(err)
				}
				inSQL[key] = true
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			wrong := 0
			for _, title := range stored {
				if title.Type != typ {
					continue
				}
				if inGo := policy.Allowed(viewer, title); inGo != inSQL[title.Key] {
					if wrong++; wrong <= 5 {
						t.Errorf("%s, %s: %q (enforced %q): SQL shows it %t, Go %t", spec, typ, title.ContentRating, title.EnforcementRating, inSQL[title.Key], inGo)
					}
				}
			}
			if wrong > 5 {
				t.Errorf("%s, %s: %d of %d ratings differ", spec, typ, wrong, len(titles)/2)
			}
		}
	}
	if store.DialectOf(c.db) == store.SQLite && len(ratings) < 500 {
		t.Fatalf("only %d ratings in the table", len(ratings))
	}
}

// A rating of a level that names no country counts for a list of what stays
// out, and not for a list of what is let in.
func TestShareRatingsWithoutACountry(t *testing.T) {
	policy, err := safety.New(t.Context(), store.OpenTest(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, rating := range []string{"18", "19+", "18+", "+18"} {
		for _, tc := range []struct {
			spec string
			want bool
		}{{"contentRating!=NC-17", false}, {"contentRating!=TV-MA", false}, {"contentRating=NC-17", false}, {"contentRating!=PG", true}} {
			policy.SetPlexShare(func(*core.User) safety.PlexShare { return safety.PlexShare{FilterMovies: tc.spec} })
			title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, ContentRating: rating, EnforcementRating: "NC-17"}
			if got := policy.Allowed(&core.User{ID: 9}, &title); got != tc.want {
				t.Errorf("%s, %q: shown %t, want %t", tc.spec, rating, got, tc.want)
			}
		}
	}
}
