package overlays

import (
	_ "embed"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Ether's own selection of film directors and series creators.
//
//go:embed sash_makers.txt
var sashMakerNames string

var sashMakers = sashPeople(sashMakerNames)

func sashPeople(names string) map[string]struct{} {
	people := make(map[string]struct{})
	for name := range strings.SplitSeq(names, "\n") {
		if key := core.FoldSearchText(name); key != "" {
			people[key] = struct{}{}
		}
	}
	return people
}
