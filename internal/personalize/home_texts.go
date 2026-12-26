package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// What a Home showed lies in personalize_home_impressions as one text for each viewer and
// half minute. The views take single rows and titles out of it, and SQLite reads the whole
// text from the disk again for them. That is right for the few Homes a play can have come
// from. Whoever counts over weeks reads each text once here and counts in Go.
//
// The texts come in short reads, and nothing is open between two of them: SQLite's log can
// be emptied, and whoever waits for a page goes first.
const (
	homesAtOnce     = 128
	homeTextAtOnce  = 2 << 20
	homesPauseAtAll = 2 * time.Minute
)

// everyViewer in the place of a viewer means all of them, and comes before the first one.
const everyViewer = int64(math.MinInt64)

// eachHome calls visit with the rows of every Home that was recorded in the window after
// or a later one, the oldest first, of one viewer or of everyViewer, one after the other. T has
// those fields of homeObservation that are asked for.
func eachHome[T any](ctx context.Context, db *sql.DB, viewer, after int64, visit func(viewer, window int64, rows []T) error) error {
	left := homesPauseAtAll
	for next := everyViewer; ; {
		one := viewer
		if viewer == everyViewer {
			var err error
			if one, err = nextHomeViewer(ctx, db, next); err != nil || one == next {
				return err
			}
			next = one
		}
		for from, more := after-1, true; more; {
			began := time.Now()
			if err := store.GiveWay(ctx, db, left); err != nil {
				return err
			}
			left -= time.Since(began)
			texts, some, err := homeTexts(ctx, db, one, from, left > 0)
			if err != nil {
				return err
			}
			for _, text := range texts {
				var rows []T
				if err := json.Unmarshal(text.payload, &rows); err != nil {
					return err
				}
				if err := visit(one, text.window, rows); err != nil {
					return err
				}
				from = text.window
			}
			more = some
		}
		if viewer != everyViewer {
			return nil
		}
	}
}

// nextHomeViewer is the next viewer that has a Home, or after when none follows.
func nextHomeViewer(ctx context.Context, db *sql.DB, after int64) (int64, error) {
	next := after
	err := store.WorkDB(ctx, db).QueryRowContext(ctx, `SELECT user_id FROM personalize_home_impressions WHERE user_id>? ORDER BY user_id LIMIT 1`, after).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return next, err
}

const homeTextsSQL = `SELECT window_id,payload FROM personalize_home_impressions
	WHERE user_id=? AND window_id>? ORDER BY window_id LIMIT ?`

type homeText struct {
	window  int64
	payload []byte
}

// homeTexts is one short read. more tells that it ended before the last Home. With giveWay
// it also ends when somebody waits.
func homeTexts(ctx context.Context, db *sql.DB, viewer, after int64, giveWay bool) (texts []homeText, more bool, err error) {
	rows, err := store.WorkDB(ctx, db).QueryContext(ctx, homeTextsSQL, viewer, after, homesAtOnce)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for size := 0; rows.Next(); {
		var text homeText
		if err := rows.Scan(&text.window, &text.payload); err != nil {
			return nil, false, err
		}
		texts = append(texts, text)
		if size += len(text.payload); size >= homeTextAtOnce || giveWay && store.SomebodyWaits(ctx, db) {
			return texts, true, nil
		}
	}
	return texts, len(texts) == homesAtOnce, rows.Err()
}

// eachDay calls read with every day after from that next finds. next takes args and a day
// and gives the first one after it, or none.
func (s *sqlStore) eachDay(ctx context.Context, from int, next string, args []any, read func(db *sql.DB, day int) error) error {
	db := store.WorkDB(ctx, s.db)
	for day := from; ; {
		var following sql.NullInt64
		if err := db.QueryRowContext(ctx, next, append(args[:len(args):len(args)], day)...).Scan(&following); err != nil || !following.Valid {
			return err
		}
		day = int(following.Int64)
		if err := read(db, day); err != nil {
			return err
		}
	}
}
