package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type PantryItem struct {
	ID int64 `json:"id"`
	Name string `json:"name"`
	Quantity float64 `json:"quantity"`
	Unit string `json:"unit"`
	Category string `json:"category"`
	ExpirationDate string `json:"expiration_date,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

type Store struct {
	sqlDB *sql.DB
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

	if err:= store.configurePragmas(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("configure sqlite pragmas: %w", err)
	}

	if err:= store.migrate(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}

	return store, nil
}

func (store *Store) Close() error {
	return store.sqlDB.Close()
}

func (store *Store) configurePragmas(ctx context.Context) error {
	pragmas := []string {
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA foreign_keys = ON;`,
	}

	for _, stmt := range pragmas {
		if _, err := store.sqlDB.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s:%w", stmt, err)
		}
	}
	return nil
}

func (store *Store) migrate(ctx context.Context) error {
	schema := `
	CREATE TABLE IF NOT EXISTS pantry_items (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		quantity REAL NOT NULL DEFAULT 0,
		unit TEXT NOT NULL DEFAULT 'count',
		category TEXT NOT NULL DEFAULT 'general',
		expiration_date TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	);`
	_, err := store.sqlDB.ExecContext(ctx, schema)
	return err
}

func (store *Store) CreateItem(ctx context.Context, item PantryItem) (PantryItem, error) {
	name := strings.TrimSpace(item.Name)
	if (name == "") {
		return PantryItem{}, fmt.Errorf("create item: name is required")
	}

	unit := strings.TrimSpace(item.Unit)
	if (unit == "") {
		unit = "count"
	}

	category := strings.TrimSpace(item.Category)
	if (category == "") {
		category = "general"
	}

	updatedAt := time.Now().UTC().Format(time.RFC3339)

	res, err := store.sqlDB.ExecContext(
		ctx,
		`INSERT INTO pantry_items (name, quantity, unit, category, expiration_date, updated_at)
		VALUES (?,?,?,?,?,?)`,
		name,
		item.Quantity,
		unit,
		category,
		strings.TrimSpace(item.ExpirationDate),
		updatedAt,
	)
	if err != nil {
		return PantryItem{}, fmt.Errorf("insert pantry item: %w", err)
	}

	id, err:= res.LastInsertId()
	if err != nil {
		return PantryItem{}, fmt.Errorf("last insert id: %w", err)
	}

	item.ID = id
	item.Name = name
	item.Unit = unit
	item.Category = category
	item.ExpirationDate = strings.TrimSpace(item.ExpirationDate)
	item.UpdatedAt = updatedAt

	return item, nil
}

func (store *Store) ListItems(ctx context.Context)([]PantryItem, error) {
	rows, err := store.sqlDB.QueryContext(
		ctx,
		`SELECT id, name, quantity, unit, category, expiration_date, updated_at
		FROM pantry_items
		ORDER BY name COLLATE NOCASE ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("query pantry items: %w", err)
	}
	defer rows.Close()

	var items []PantryItem
	for rows.Next() {
		var item PantryItem
		if err := rows.Scan(
			&item.ID,
			&item.Name,
			&item.Quantity,
			&item.Unit,
			&item.Category,
			&item.ExpirationDate,
			&item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan pantry item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pantry items: %w", err)
	}

	return items, nil
}

