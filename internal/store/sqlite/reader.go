package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jtarchie/steps/internal/store"
)

var _ store.Reader = (*Reader)(nil)

// Reader reads across every pipeline in one state file — see store.Reader for
// why crossing them is a separate type at all.
//
// From a Store it shares that handle's connection rather than opening its own:
// the same file, the same WAL, and no second handle to keep in step. From
// OpenReader it owns one, because there is no Store to borrow from — which is
// the only difference between the two, and what `owned` records so Close knows
// whether the connection is its to close.
type Reader struct {
	db *sql.DB
	// owned is false for a Reader borrowing a Store's connection. Closing that
	// one would leave the Store holding a dead handle, and the Store's own
	// Close is what checkpoints the WAL.
	owned bool
}

// Reader returns an unscoped reader over the same file this handle is scoped
// to. Reading through it crosses pipelines by construction, so every method
// on it names which ones it wants.
func (s *Store) Reader() store.Reader { return &Reader{db: s.reads} }

// OpenReader opens a state file for cross-pipeline reading, with no pipeline
// to scope to and none to become.
//
// Every other way into this package registers the pipeline it was handed:
// OpenStore creates the directory, the file and a pipelines row, which is
// right for a command about to record something and wrong for one that is
// only asking. `steps runs --db shared.db` has no pipeline to name, so it
// has nothing to register — and a read command that left a database (or an
// invented pipeline) behind would be a surprising answer to a question about
// history.
//
// It refuses a file that is not there rather than creating one. The sqlite
// driver connects lazily, so an absent path otherwise becomes an empty
// database at the first query, and "no runs" and "no such file" are not the
// same answer.
func OpenReader(path string) (*Reader, error) {
	_, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("could not open state db %q: %w", path, err)
	}

	db, err := openReadOnlyDB(path)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()

	// Refused, never stamped: OpenStore blesses a version-0 file when it just
	// created it, and a reader never creates one, so a zero it sees is either
	// a build older than the check or a file a writer has this instant
	// created and not yet filled in. Stamping either would be a write from a
	// command whose whole contract is that it only asks.
	found, err := readSchemaVersion(ctx, db, path)
	if err != nil {
		_ = db.Close()

		return nil, err
	}

	if found != schemaVersion {
		// Told apart by whether the schema is THERE. A database mid-creation
		// has a file and no tables, and answering that with "written by a
		// different version of steps — delete the file" is both wrong and the
		// worst possible advice: it is the operator's brand new database,
		// being written by the run they just started. Racing the first-ever
		// `steps run` on a fresh checkout is all it takes.
		empty, checkErr := schemaMissing(ctx, db)

		_ = db.Close()

		if checkErr != nil {
			return nil, checkErr
		}

		if empty {
			return nil, fmt.Errorf("%w: %s", store.ErrNoState, path)
		}

		return nil, schemaVersionError(path, found)
	}

	return &Reader{db: db, owned: true}, nil
}

// schemaMissing reports a database that does not have this package's tables.
func schemaMissing(ctx context.Context, db *sql.DB) (bool, error) {
	var name string

	err := db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'pipelines'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("could not read the schema of the state db: %w", err)
	}

	return false, nil
}

// OpenExisting scopes a handle to a pipeline that is ALREADY in the file,
// rather than to one this call creates.
//
// OpenStore registers what it is handed, which is right for a command about
// to record something: `steps run new.yml` should not have to announce the
// pipeline first. It is wrong for a command that only asks, and the
// difference is not academic — `steps runs typo.yml` used to leave `typo` in
// the pipelines table forever, and answer "no job runs recorded", which is
// what a pipeline that has never run says too. A read that invents its own
// subject cannot tell you that you misspelled it.
//
// The handle it returns is an ordinary Store, deliberately: the ~60 scoped
// reads are already written and a read-only twin of them would be sixty
// chances to diverge. What differs is how the scope was obtained — resolved,
// never created.
func OpenExisting(path, pipelineName string) (*Store, error) {
	reader, err := OpenReader(path)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()

	var id int64

	err = reader.db.QueryRowContext(ctx,
		`SELECT id FROM pipelines WHERE name = ?`, pipelineName).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// Named alongside what the file does hold: the mistake this catches
		// is a name that is nearly right, and the fix is almost always
		// visible in the list. Read through the reader still open here, not a
		// second one.
		held, listErr := reader.names(ctx)

		_ = reader.Close()

		if listErr != nil {
			return nil, listErr
		}

		return nil, fmt.Errorf("%w: %s is not in %s, which holds: %s",
			store.ErrNoSuchPipeline, pipelineName, path, held)
	}

	if err != nil {
		_ = reader.Close()

		return nil, fmt.Errorf("could not resolve pipeline %q in %q: %w", pipelineName, path, err)
	}

	return &Store{db: reader.db, reads: reader.db, path: path, pipeline: pipelineName, pipelineID: id, skipsCompaction: true}, nil
}

// names is the "did you mean" half of the refusal above.
func (r *Reader) names(ctx context.Context) (string, error) {
	rows, err := r.Pipelines(ctx)
	if err != nil {
		return "", err
	}

	if len(rows) == 0 {
		return "nothing", nil
	}

	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}

	return strings.Join(names, ", "), nil
}

// Close releases the connection, if this Reader is the one that opened it.
func (r *Reader) Close() error {
	if !r.owned {
		return nil
	}

	err := r.db.Close()
	if err != nil {
		return fmt.Errorf("could not close state db: %w", err)
	}

	return nil
}

// Pipelines lists every pipeline recorded in the file, by name.
//
// Ordered by name so a listing is stable rather than in the order rows
// happened to be created — a page whose entries move between reloads reads as
// a bug even when nothing changed.
func (r *Reader) Pipelines(ctx context.Context) ([]store.PipelineRow, error) {
	return collect(ctx, r.db, "pipelines", `
		SELECT p.name, p.path, COALESCE(v.sha, ''), p.paused_at IS NOT NULL, p.one_off,
		       p.set_by, p.set_at, p.renamed_by, p.renamed_at
		FROM pipelines p
		LEFT JOIN pipeline_revisions v ON v.id = p.current_revision_id
		ORDER BY p.name
	`, nil, func(rows *sql.Rows) (store.PipelineRow, error) {
		var (
			row                                store.PipelineRow
			setBy, setAt, renamedBy, renamedAt sql.NullString
		)

		err := rows.Scan(&row.Name, &row.Path, &row.CurrentSHA, &row.Paused, &row.OneOff, &setBy, &setAt, &renamedBy, &renamedAt)
		row.Provenance = provenance(setBy, setAt, renamedBy, renamedAt)

		return row, err //nolint:wrapcheck // collect wraps it with the query's own context
	})
}

// PendingPipelines names the pipelines with a pending queue row.
func (r *Reader) PendingPipelines(ctx context.Context) ([]string, error) {
	return collect(ctx, r.db, "pending pipelines", `
		SELECT p.name FROM pipelines p
		WHERE EXISTS (SELECT 1 FROM trigger_queue q WHERE q.pipeline_id = p.id AND q.status = 'pending')
		ORDER BY p.name
	`, nil, func(rows *sql.Rows) (string, error) {
		var name string

		return name, rows.Scan(&name)
	})
}

// RecentRuns returns the newest runs across the NAMED pipelines, newest
// first.
//
// The names are a filter in SQL, not applied to the result, and the
// difference is load-bearing: a state file may hold a pipeline this process
// does not serve, and fetching a limit and then dropping those rows would
// show fewer runs the busier the unserved pipeline is. Naming none asks for
// none — an empty served list is a configuration worth reporting, never a
// wildcard.
func (r *Reader) RecentRuns(ctx context.Context, pipelines []string, limit int) ([]store.CrossRunRow, error) {
	if len(pipelines) == 0 {
		return nil, nil
	}

	args := []any{jsonList(pipelines), rowLimit(limit)}

	// One ordering pass over the joined rows rather than a query per pipeline
	// merged afterwards: a merge would have to fetch `limit` from each to be
	// correct, and gets the interleaving wrong the moment it does not.
	query := `
		SELECT p.name, ` + runColumnsR + `
		FROM runs r
		JOIN pipelines p ON p.id = r.pipeline_id
		WHERE p.name IN (SELECT value FROM json_each(?))
		ORDER BY r.started_at DESC, r.rowid DESC
		LIMIT ?
	`

	return collect(ctx, r.db, "runs across pipelines", query, args, func(rows *sql.Rows) (store.CrossRunRow, error) {
		var row store.CrossRunRow

		// Through scanRunRow rather than around it: runColumns exists because
		// a second call site that read its own subset made Replayed() answer
		// differently depending on who loaded the row. Selecting the same
		// list and then scanning it by hand would reintroduce exactly that,
		// one argument order at a time.
		inner, err := scanRunRow(withLeadingDest{rows: rows, extra: []any{&row.Pipeline}})
		row.RunRow = inner

		return row, err
	})
}

// withLeadingDest lets a scanner that knows one column list read a row that
// has extra columns in front of it.
type withLeadingDest struct {
	rows  *sql.Rows
	extra []any
}

func (w withLeadingDest) Scan(dest ...any) error {
	return w.rows.Scan(append(append([]any{}, w.extra...), dest...)...) //nolint:wrapcheck // the caller names the row it was reading
}

// HasNothingRecorded reports a path that exists but holds no steps schema —
// the window between a writer creating the file and filling it in, and the
// answer a reader gives instead of claiming the file is from another build.
//
// A function rather than an exported error check at every call site: the CLI
// asks this BEFORE opening, so there is no handle to classify an error from.
func HasNothingRecorded(path string) bool {
	reader, err := OpenReader(path)
	if err != nil {
		return errors.Is(err, store.ErrNoState)
	}

	_ = reader.Close()

	return false
}

// Attach is a writable handle on a pipeline ALREADY in the file, over the file's shared pools, registering nothing: a write that must not resurrect a pipeline a destroy just removed (a login refreshed late) goes through this, and the foreign key refuses it if the row goes between this open and the write.
func Attach(path, pipelineName string) (*Store, error) {
	_, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("could not open state db %q: %w", path, err)
	}

	held, err := acquirePools(context.Background(), path)
	if err != nil {
		return nil, err
	}

	found, err := readSchemaVersion(context.Background(), held.reads, path)
	if err == nil && found != schemaVersion {
		err = schemaVersionError(path, found)
	}

	if err != nil {
		_ = held.drop()

		return nil, err
	}

	var id int64

	err = held.reads.QueryRowContext(context.Background(), `SELECT id FROM pipelines WHERE name = ?`, pipelineName).Scan(&id)
	if err != nil {
		_ = held.drop()

		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s is not in %s", store.ErrNoSuchPipeline, pipelineName, path)
		}

		return nil, fmt.Errorf("could not resolve pipeline %q in %q: %w", pipelineName, path, err)
	}

	return &Store{db: held.db, reads: held.reads, shared: held, path: path, pipeline: pipelineName, pipelineID: id}, nil
}
