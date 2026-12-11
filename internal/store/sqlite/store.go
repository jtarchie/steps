// Package sqlite is the sqlite driver for the state database: the schema, the
// SQL and the connection pragmas behind internal/store's contract.
//
// It owns those end to end rather than sharing a dialect with a second driver,
// which is what lets each use its database's own answers — sqlite's rowid for
// insertion order here, a serial id and SKIP LOCKED elsewhere — instead of the
// intersection of both.
//
// Only internal/cli constructs one; every other package takes the store.Store
// it was handed.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"

	_ "modernc.org/sqlite" // registers the "sqlite" driver name used by sql.Open below

	"github.com/jtarchie/steps/internal/store"
)

// The assertion is here rather than at a call site so a method that drifts
// from store.Store is a build error in this package.
var _ store.Store = (*Store)(nil)

// Store is the sqlite-backed persistence layer for job-run/node state, scoped
// to one pipeline.
//
// pipelineID is why every method below reads like it always did: a state file
// may hold several pipelines, and rather than thread a pipeline through sixty
// signatures, the handle IS the scope. A caller cannot forget to pass it and
// cannot pass the wrong one; `steps web` serving three pipelines from one file
// holds three of these.
type Store struct {
	db *sql.DB
	// reads is the pool every SELECT-only method runs on, beside the single
	// writer connection db is. Under WAL a reader never waits on a writer,
	// but a pool of ONE made it: a listing queued behind whatever write
	// transaction the handle was in — a prune at the end of a build, a
	// check's thousand-row report — because the queue was the pool's, not
	// the database's. For a handle that only resolved its pipeline
	// (OpenExisting) it is the same pool as db.
	reads *sql.DB
	// shared is the per-file pools db and reads came from, nil for a handle
	// that opened its own connection (OpenExisting).
	shared     *pools
	released   atomic.Bool
	path       string
	pipeline   string
	pipelineID int64
	// skipsCompaction marks an OpenExisting handle: it still writes (approve, answer, release), but its Close must not compact or checkpoint the file under a live daemon's write lock, nor touch a file whose write bit is off when it only read.
	skipsCompaction bool
	held            atomic.Pointer[[]store.HeldPin]
}

// OpenStore opens (creating if necessary) the sqlite database at path, applies
// the schema, and scopes the returned handle to the named pipeline — creating
// its row on first sight. The parent directory is created if it doesn't exist.
//
// pipelineName is an identity, not a path: it defaults to the YAML's base name
// and is overridden with --name. See the pipelines table.
func OpenStore(path, pipelineName string) (*Store, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		return nil, fmt.Errorf("could not create state directory for %q: %w", path, err)
	}

	err = createPrivate(path)
	if err != nil {
		return nil, err
	}

	held, err := acquirePools(context.Background(), path)
	if err != nil {
		return nil, err
	}

	id, err := initDB(context.Background(), held.db, path, pipelineName)
	if err != nil {
		_ = held.drop()

		return nil, err
	}

	return &Store{db: held.db, reads: held.reads, shared: held, path: path, pipeline: pipelineName, pipelineID: id}, nil
}

// createPrivate makes a database that is not there yet, owner-only.
//
// sqlite creates a file under the process umask, 0644 on most machines, and
// what lands in this one is not public: agent transcripts, every command's
// output, and webhook bodies whose contents a sender chose. The mode is set
// at creation and never again — an operator who widened it meant to — and
// sqlite gives the -wal and -shm it creates beside the file the file's own
// mode, so the log is as private as the database.
func createPrivate(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the path is the operator's --db
	if err != nil {
		return fmt.Errorf("could not create state db %q: %w", path, err)
	}

	err = file.Close()
	if err != nil {
		return fmt.Errorf("could not create state db %q: %w", path, err)
	}

	return nil
}

// initDB creates the schema, stamps it, and registers the pipeline under ONE
// transaction, returning the pipeline's id.
//
// One transaction because a reader tells a file mid-creation from an old one
// by whether the schema is there (see OpenReader): tables committed ahead of
// the stamp are a file "written by a different build" for the instant between
// the two, and the reader's advice for that is to delete it. `_txlock=immediate`
// takes the write lock at BEGIN, so under WAL a concurrent reader sees either
// nothing or all of it.
func initDB(ctx context.Context, db *sql.DB, path, pipelineName string) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("could not open state db %q: %w", path, err)
	}

	defer func() { _ = tx.Rollback() }()

	err = initSchema(ctx, tx, path)
	if err != nil {
		return 0, err
	}

	id, err := registerPipeline(ctx, tx, pipelineName, path)
	if err != nil {
		return 0, err
	}

	err = tx.Commit()
	if err != nil {
		return 0, fmt.Errorf("could not open state db %q: %w", path, err)
	}

	return id, nil
}

// initSchema applies the DDL and the version stamp to an open transaction;
// the commit is the caller's, and TestSchemaAndStampLandInOneCommit holds it
// open to prove nothing shows before it.
func initSchema(ctx context.Context, tx *sql.Tx, path string) error {
	_, err := tx.ExecContext(ctx, schema)
	if err != nil {
		return fmt.Errorf("could not migrate state db %q: %w", path, err)
	}

	return checkSchemaVersion(ctx, tx, path)
}

// executor is what a query needs from either a connection or a transaction.
type executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// openDB opens the writer's connection. Its DSN sets these pragmas on the
// connection at open time, plus the transaction mode:
//   - busy_timeout makes a writer wait for the write lock instead of
//     failing immediately with SQLITE_BUSY.
//   - journal_mode=WAL lets readers proceed concurrently with a writer,
//     which the default rollback journal serializes.
//   - foreign_keys turns on constraint ENFORCEMENT, which SQLite leaves
//     off per connection unless asked.
//   - _txlock=immediate takes the write lock when a transaction BEGINS
//     rather than when it first writes.
//
// foreign_keys is on so that a declared constraint means something: a
// REFERENCES clause is a rule the database keeps, not documentation — and
// ON DELETE CASCADE is how a row takes its dependents with it instead of
// leaving orphans for application code to remember. Retention leans on
// exactly that (see pruneRuns).
//
// _txlock=immediate is not a tuning knob. A deferred transaction that reads
// and then writes — which is what RecordVersions is, assigning check_order
// from a MAX it just read — has to UPGRADE its lock, and SQLite refuses an
// upgrade that would have to wait, returning SQLITE_BUSY immediately rather
// than honoring busy_timeout, because waiting there could deadlock two
// transactions against each other. Taking the write lock up
// front turns that into an ordinary wait. Within one process this cannot
// arise at all — every handle on a file shares its one writer (see
// pools) — but a second process on the file, `steps pipeline set`'s
// enqueue or a `steps run --db`, is a second writer, and every one of
// them enqueues.
//
// Every transaction in this package is a writer, so there is no
// read-only transaction paying for the stricter lock.
//
// synchronous=NORMAL is the other half of choosing WAL. At the default,
// FULL, every commit fsyncs the log — and the event sink commits once per
// event, so a build paid a disk flush per line of output (measured: 98µs
// an append, 62µs at NORMAL). Under WAL, NORMAL syncs the log at
// checkpoints and before every truncation, which is enough that a crash
// of the process or the machine can never corrupt the database and an
// application crash loses nothing; only a power loss can take back the
// last few commits, and a build cut off that way is one ResetStaleRunning
// aborts at the next start anyway, with or without its final events.
//
// WAL is recorded in the database file header, so the conversion happens
// exactly once and every later connection's pragma is a cheap no-op. No
// retry loop guards the conversion: OpenStore is called once per process
// at startup, so a single `steps` process is never racing another PROCESS
// to convert the same brand-new file — the only scenario in which
// busy_timeout fails to cover the conversion's exclusive lock.
//
// Two more pragmas exist for retention rather than for speed, and they are
// what turns a delete into free disk:
//   - auto_vacuum=incremental marks freed pages for reuse and lets
//     PRAGMA incremental_vacuum hand them back to the filesystem. Without
//     it a pruned database keeps every page it ever allocated — the file
//     never shrinks, it only stops growing, which is not what anyone means
//     by bounding a footprint. incremental rather than full: full vacuums on
//     every commit, paying for compaction in the middle of a build.
//   - journal_size_limit caps the write-ahead log, which is otherwise
//     truncated only at a checkpoint no long-lived `steps web` ever
//     reaches on its own. An unbounded WAL is a second copy of the database
//     growing beside it.
//
// auto_vacuum is recorded in the file header and can only be SET on an empty
// database, so this takes effect for databases steps creates; an existing one
// keeps its mode until it is vacuumed. That is why Close still checkpoints
// explicitly rather than relying on the mode alone.
//
// A reader does not come through here: openReadPool and openReadOnlyDB drop
// every pragma that writes.
func openDB(path string) (*sql.DB, error) {
	return openDSN(path, "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"+
		"&_pragma=auto_vacuum(incremental)&_pragma=journal_size_limit(67108864)&_txlock=immediate", 1)
}

// readPoolSize bounds the reader connections one FILE holds in this process,
// every pipeline's handle sharing them (see pools). The driver is pure Go, so a
// read is CPU on this process: past a connection per core one more only queues
// somewhere else, and under four a browser's parallel requests wait on a
// daemon's own polls and drains.
var readPoolSize = max(4, runtime.GOMAXPROCS(0))

// openReadPool opens the connections a Store's SELECT-only methods run on.
//
// The reader's pragmas, since it only ever reads — and above all no
// _txlock=immediate, which would make every statement here a writer queued
// behind the real one, undoing the point of a second pool. WAL readers see
// every committed transaction at the moment their statement starts, and
// every write in this package has committed before its method returns, so a
// read after a write through one handle sees it.
//
// cache_size is 512 KiB, a quarter of SQLite's default, because the cache is
// per CONNECTION and this pool is one per core: a page that misses is a pread
// the OS page cache answers, where the default held up to readPoolSize copies
// of it in this process's heap.
//
// query_only turns a write that strayed onto this pool into an error rather than a second writer racing the one connection db is.
func openReadPool(path string) (*sql.DB, error) {
	return openDSN(path, "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=cache_size(-512)&_pragma=query_only(1)", readPoolSize)
}

// openReadOnlyDB opens an existing file for a reader.
//
// Every pragma the writer sets that WRITES is dropped: journal_mode and
// auto_vacuum are recorded in the file header and journal_size_limit sizes a
// log only a writer creates. They are set on connect, so a reader carrying
// them modifies the database before it has read anything — which is both a
// broken promise and, against a file the operator has made read-only, an
// outright failure to open.
//
// _txlock=immediate stays, because it is not set on connect: it only changes
// what BEGIN takes, and no read here begins a transaction. OpenExisting's
// handle is also the one approve, answer and release write through while a
// daemon writes the same file, and a deferred transaction there that read
// before writing would be refused SQLITE_BUSY at once rather than wait.
//
// busy_timeout stays: a reader still waits behind a daemon's writer rather
// than failing instantly. foreign_keys stays because it costs nothing and
// keeps every handle in this package answering the same way.
func openReadOnlyDB(path string) (*sql.DB, error) {
	return openDSN(path, "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate", 1)
}

// openDSN opens a pool of at most conns connections on the file.
//
// The writer's pool is ONE connection: SQLite allows one writer at a time
// whatever the pool size, so a second connection could only wait on the
// first through busy_timeout — a sleep-and-retry loop — where the pool's
// queue hands the connection over the moment it is free. Reads are the pool
// that may be wider (see openReadPool).
func openDSN(path, dsn string, conns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+dsn)
	if err != nil {
		return nil, fmt.Errorf("could not open state db %q: %w", path, err)
	}

	db.SetMaxOpenConns(conns)
	// database/sql's default keeps two: a wider pool closed every connection a
	// burst opened past that, and reopened it, pragmas and all, for the next.
	db.SetMaxIdleConns(conns)

	return db, nil
}

// registerPipeline resolves the name to its row id, inserting it the first
// time.
//
// It does NOT fill in the path: what belongs in that column is where the
// pipeline's YAML lives, and this function is given the state file — the same
// string for every pipeline sharing one, which is no answer at all to "which
// checkout is `infra`". Only a command that LOADED the YAML knows, and
// SetSourcePath is how it says so.
func registerPipeline(ctx context.Context, db executor, name, path string) (int64, error) {
	if name == "" {
		return 0, errors.New("a state store needs a pipeline name; pass --name or let it default to the pipeline file's base name")
	}

	_, err := db.ExecContext(ctx, `
		INSERT INTO pipelines (name, path) VALUES (?, '')
		ON CONFLICT(name) DO NOTHING
	`, name)
	if err != nil {
		return 0, fmt.Errorf("could not register pipeline %q in %q: %w", name, path, err)
	}

	var id int64

	err = db.QueryRowContext(ctx, `SELECT id FROM pipelines WHERE name = ?`, name).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("could not read pipeline %q from %q: %w", name, path, err)
	}

	return id, nil
}

// SetSourcePath records where this pipeline's YAML lives, for whoever reads
// the file back — `steps runs --db shared.db` lists it, and a name alone
// does not say which of two checkouts `pipeline` is.
//
// Written on every open by the commands that load a pipeline, so a checkout
// that moves stops reporting where it used to live. A read-only command has
// nothing to correct and does not call this: it would be recording a path it
// never resolved.
func (s *Store) SetSourcePath(ctx context.Context, source string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE pipelines SET path = ? WHERE id = ?`, source, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record the source path of pipeline %q: %w", s.pipeline, err)
	}

	return nil
}

// Pipeline is the name this handle is scoped to.
func (s *Store) Pipeline() string { return s.pipeline }

// Description is the state file behind this handle. Two handles reporting the
// same description share a file — which is what a shared state file makes
// possible, and what lets a caller ask one Reader about several pipelines at
// once instead of querying each and merging.
//
// A path is already safe to print, so this driver has nothing to redact; a
// network driver returns a credential-free URL for the same string's purpose.
func (s *Store) Description() string { return s.path }

// Close reclaims what retention freed and closes the underlying connection.
//
// Both reclaims are best-effort and deliberately ignored: a database that could
// not be compacted is still a valid database, and failing Close over it would
// turn a housekeeping problem into a failed command. Deleting rows only marks
// pages free, so without this a pruned file never shrinks — it just stops
// growing.
func (s *Store) Close() error {
	ctx := context.Background()

	// A reader compacts nothing. Both statements below are writes — one moves
	// pages, the other rewrites the log — so a `steps runs` that ran them
	// changed the file it was only asked to read, took the write lock a live
	// daemon holds, and failed outright on a file with the write bit off.
	if s.skipsCompaction {
		return s.Release()
	}

	// The file's last holder compacts it; anyone earlier would do it under the write lock its neighbours are still using.
	if !s.detach() {
		return nil
	}

	// Readers first: a read transaction still open past the checkpoint below is what keeps it from truncating the log.
	s.closeReads()

	// Nothing else ever gives the planner table statistics. SQLite's own advice for a closing connection; bounded by an analysis limit, and a no-op when the tables have not changed much.
	// ponytail: a daemon only gets fresh statistics at exit; run `PRAGMA optimize` on a timer if a long-lived plan is ever seen going stale.
	_, _ = s.db.ExecContext(ctx, `PRAGMA optimize`)

	// Hands freed pages back to the filesystem, unbounded and under the whole file's write lock: fine at a process's own exit, and why a handle let go mid-life, beside neighbours still writing, takes Release instead.
	_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum`)

	// Folds the write-ahead log back into the database and truncates it, so the
	// footprint on disk is the database rather than the database plus however
	// large the log grew during a long watch.
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)

	return s.closeDB()
}

// Release closes the connection without Close's reclaim, which holds the file's write lock as long as it takes: measured 31s after a destroy freed a gigabyte, with other pipelines' writes to the file failing SQLITE_BUSY.
func (s *Store) Release() error {
	if !s.detach() {
		return nil
	}

	s.closeReads()

	return s.closeDB()
}

// detach lets go of this handle's claim on the connections, once however often
// it is called, and reports whether they are now the caller's to close.
func (s *Store) detach() bool {
	if s.released.Swap(true) {
		return false
	}

	return s.shared == nil || s.shared.release()
}

func (s *Store) closeDB() error {
	err := s.db.Close()
	if err != nil {
		return fmt.Errorf("could not close state db: %w", err)
	}

	return nil
}

// closeReads lets the read pool go; a handle that resolved rather than registered its pipeline reads through its one connection, which Release closes.
func (s *Store) closeReads() {
	if s.reads != s.db {
		_ = s.reads.Close()
	}
}
