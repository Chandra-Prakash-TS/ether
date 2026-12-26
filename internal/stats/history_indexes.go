package stats

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// Keep index membership independent of the failure badge shown on each row.
// SQLite requires the same predicate in the query and in a forced partial
// index. Delivery already covers every adapter row with bytes and every row
// with a picture, so failure classification for those rows cannot change
// index membership.
const historyRecorded = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ((start_failed=1 AND pictured=0) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) OR error<>''))`

func init() {
	const recordedByStart = `
CREATE INDEX stats_history_totals_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;
`
	const refusedByStart = `CREATE INDEX stats_history_refused_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRefused + `;`
	const recordedByViewer = `
CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded + `;
`
	const refusedByViewer = `CREATE INDEX stats_history_refused_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRefused + `;`
	const byStart = recordedByStart + refusedByStart
	const byViewer = recordedByViewer + refusedByViewer
	store.Register("stats", 30, byStart+byViewer)
	store.RegisterDialect("stats", 30, store.Postgres, byStart)
	store.Register("stats", 32, `SELECT 1;`)
	store.RegisterDialect("stats", 32, store.Postgres, byViewer)

	// Fresh databases of the first betas have these indexes with another predicate under
	// the same steps. /39 drops those, and what is missing is built after the server
	// listens. Everybody else has had them since v0.4.1.
	var sqlite, postgres strings.Builder
	for _, schema := range []*strings.Builder{&sqlite, &postgres} {
		schema.WriteString(recordedByStart + recordedByViewer)
	}
	for _, dim := range historyDimensions {
		create := `CREATE INDEX stats_history_search_` + dim.name + ` ON stats_plays(` + dim.expression("") + `,started DESC`
		sqlite.WriteString(create + `,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;`)
		postgres.WriteString(create + `) INCLUDE (user_id,watched_ms,completed) WHERE ` + historyRecorded + `;`)
	}
	store.Register("stats", 39, "SELECT 1;")
	var drops []string
	for _, name := range historyRecordedIndexes() {
		drops = append(drops, `DROP INDEX IF EXISTS `+name)
	}
	store.RegisterSQLiteApply("stats", 39, dropStaleHistoryIndexes(`SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`,
		func(definition string) bool { return !strings.HasSuffix(definition, ` WHERE `+historyRecorded) }))
	store.RegisterSQLiteSchemaChanges("stats", 39, strings.Join(drops, ";"))
	// PostgreSQL shows a predicate in its own spelling. The first betas' asks for the
	// protocol too.
	store.RegisterPostgresApply("stats", 39, dropStaleHistoryIndexes(`SELECT pg_get_indexdef(to_regclass(?))`,
		func(definition string) bool { return strings.Contains(definition, "client_protocol") }))
	build := func(schema *strings.Builder) string {
		return strings.ReplaceAll(schema.String(), "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ")
	}
	store.RegisterAfterVersion("stats_history_indexes", 1, "stats", 39)
	store.Register("stats_history_indexes", 1, build(&sqlite))
	store.RegisterDialect("stats_history_indexes", 1, store.Postgres, build(&postgres))
}

func historyRecordedIndexes() []string {
	names := []string{"stats_history_totals_by_start", "stats_history_totals_by_viewer"}
	for _, dim := range historyDimensions {
		names = append(names, `stats_history_search_`+dim.name)
	}
	return names
}

// dropStaleHistoryIndexes drops those that are defined with another predicate.
func dropStaleHistoryIndexes(definitionOf string, stale func(definition string) bool) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		for _, name := range historyRecordedIndexes() {
			var definition sql.NullString
			if err := tx.QueryRowContext(ctx, definitionOf, name).Scan(&definition); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if definition.Valid && stale(strings.TrimSpace(definition.String)) {
				if _, err := tx.ExecContext(ctx, `DROP INDEX `+name); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// historyIndexed reports whether SQLite has every index that the history names. Without
// one it finds its own way, until the index is built.
func (s *Service) historyIndexed(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) bool {
	if s.historyIndexesThere.Load() {
		return true
	}
	names := historyRecordedIndexes()
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	var there int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name IN (?`+strings.Repeat(",?", len(names)-1)+`)`, args...).Scan(&there)
	if err != nil || there != len(names) {
		return false
	}
	s.historyIndexesThere.Store(true)
	return true
}
