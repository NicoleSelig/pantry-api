// Package db stores pantry items, their batches and a history of stock events in SQLite.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DateLayout is the format of calendar dates: purchase, frozen and expiration dates.
const DateLayout = "2006-01-02"

// Storage locations for a batch.
const (
	LocationPantry  = "pantry"
	LocationFridge  = "fridge"
	LocationFreezer = "freezer"
)

// DefaultFreezerLifeDays estimates how long a frozen batch keeps its quality
// when its item has no freezer_life_days of its own.
const DefaultFreezerLifeDays = 180

var (
	ErrNotFound      = errors.New("not found")
	ErrDuplicateItem = errors.New("pantry item already exists")
	ErrUnitMismatch  = errors.New("unit does not match the item's unit")
)

type Store struct {
	sqlDB *sql.DB
}

// queryer is satisfied by both *sql.DB and *sql.Tx, so read helpers work
// inside and outside a transaction.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// rowScanner is satisfied by both *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func Open(ctx context.Context, dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	store := &Store{sqlDB: sqlDB}

	if err := store.configurePragmas(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("configure sqlite pragmas: %w", err)
	}

	if err := store.migrate(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}

	return store, nil
}

func (store *Store) Close() error {
	return store.sqlDB.Close()
}

func (store *Store) configurePragmas(ctx context.Context) error {
	pragmas := []string{
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA foreign_keys = ON;`,
	}

	for _, stmt := range pragmas {
		if _, err := store.sqlDB.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// migrations[i] upgrades the schema from version i to version i+1. The
// current version is kept in SQLite's built-in PRAGMA user_version. To change
// the schema, append a migration; never edit one that has already shipped.
var migrations = []string{
	// 0 → 1: items + batches + stock_events. Replaces the original single
	// pantry_items table, which held no data worth keeping.
	`
	DROP TABLE IF EXISTS pantry_items;

	CREATE TABLE items (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		name              TEXT NOT NULL UNIQUE COLLATE NOCASE,
		unit              TEXT NOT NULL DEFAULT 'count',
		category          TEXT NOT NULL DEFAULT 'general',
		shelf_life_days   INTEGER,
		freezer_life_days INTEGER,
		created_at        TEXT NOT NULL,
		updated_at        TEXT NOT NULL
	);

	CREATE TABLE batches (
		id                   INTEGER PRIMARY KEY AUTOINCREMENT,
		item_id              INTEGER NOT NULL REFERENCES items(id) ON DELETE CASCADE,
		quantity             REAL NOT NULL CHECK (quantity > 0),
		initial_quantity     REAL NOT NULL CHECK (initial_quantity > 0),
		location             TEXT NOT NULL CHECK (location IN ('pantry', 'fridge', 'freezer')),
		purchased_on         TEXT NOT NULL,
		frozen_on            TEXT,
		expiration_date      TEXT,
		expiration_estimated INTEGER NOT NULL DEFAULT 0,
		price_cents          INTEGER CHECK (price_cents >= 0),
		created_at           TEXT NOT NULL
	);
	CREATE INDEX batches_item_id ON batches(item_id);
	CREATE INDEX batches_expiration_date ON batches(expiration_date);

	-- History of every stock change. item_name and unit are copied in so the
	-- history survives the item being renamed or deleted.
	CREATE TABLE stock_events (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		item_id     INTEGER REFERENCES items(id) ON DELETE SET NULL,
		item_name   TEXT NOT NULL,
		unit        TEXT NOT NULL,
		batch_id    INTEGER,
		kind        TEXT NOT NULL CHECK (kind IN ('restock', 'consume', 'discard', 'adjust')),
		quantity    REAL NOT NULL,
		reason      TEXT,
		note        TEXT,
		cost_cents  INTEGER,
		occurred_on TEXT NOT NULL,
		created_at  TEXT NOT NULL
	);
	CREATE INDEX stock_events_kind_occurred_on ON stock_events(kind, occurred_on);
	`,
}

func (store *Store) migrate(ctx context.Context) error {
	var version int
	if err := store.sqlDB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this program supports (%d)", version, len(migrations))
	}

	for next := version; next < len(migrations); next++ {
		err := store.inTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[next]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, next+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("migrate to version %d: %w", next+1, err)
		}
	}
	return nil
}

// inTx runs work inside a transaction, committing if it returns nil and
// rolling back otherwise.
func (store *Store) inTx(ctx context.Context, work func(tx *sql.Tx) error) error {
	tx, err := store.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() // does nothing once Commit has succeeded

	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

func timestamp(now time.Time) string {
	return now.UTC().Format(time.RFC3339)
}

// AddDays returns the date the given number of days after a YYYY-MM-DD date.
func AddDays(date string, days int) (string, error) {
	parsed, err := time.Parse(DateLayout, date)
	if err != nil {
		return "", fmt.Errorf("parse date %q: %w", date, err)
	}
	return parsed.AddDate(0, 0, days).Format(DateLayout), nil
}

// nullIfEmpty stores an empty string as SQL NULL.
func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func intPointer(value sql.NullInt64) *int {
	if !value.Valid {
		return nil
	}
	converted := int(value.Int64)
	return &converted
}

func int64Pointer(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}

func isUniqueViolation(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") || strings.Contains(message, "constraint failed: unique")
}
