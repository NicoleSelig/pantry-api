package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Item is something you keep, such as "Ground beef". How much you have lives
// in its batches; TotalQuantity, NextExpiration and OldestFrozenOn are
// calculated from them.
type Item struct {
	ID              int64   `json:"id"`
	Name            string  `json:"name"`
	Unit            string  `json:"unit"`
	Category        string  `json:"category"`
	ShelfLifeDays   *int    `json:"shelf_life_days,omitempty"`
	FreezerLifeDays *int    `json:"freezer_life_days,omitempty"`
	TotalQuantity   float64 `json:"total_quantity"`
	NextExpiration  string  `json:"next_expiration,omitempty"`
	OldestFrozenOn  string  `json:"oldest_frozen_on,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	Batches         []Batch `json:"batches,omitempty"`
}

// ItemFilter narrows ListItems.
type ItemFilter struct {
	// Location, if set, counts only batches in that location and leaves out
	// items with no stock there.
	Location string
	// SortByExpiration lists soonest-expiring items first instead of by name.
	SortByExpiration bool
}

// ItemUpdate changes an item's details. Nil fields are left alone. A shelf
// life of 0 clears it.
type ItemUpdate struct {
	Name            *string `json:"name,omitempty"`
	Unit            *string `json:"unit,omitempty"`
	Category        *string `json:"category,omitempty"`
	ShelfLifeDays   *int    `json:"shelf_life_days,omitempty"`
	FreezerLifeDays *int    `json:"freezer_life_days,omitempty"`
}

// itemQuery selects items with totals calculated from their batches.
func itemQuery(batchCondition, where, having, orderBy string) string {
	return `
	SELECT items.id, items.name, items.unit, items.category,
		items.shelf_life_days, items.freezer_life_days,
		items.created_at, items.updated_at,
		COALESCE(SUM(batches.quantity), 0),
		MIN(batches.expiration_date) AS next_expiration,
		MIN(batches.frozen_on)
	FROM items
	LEFT JOIN batches ON batches.item_id = items.id ` + batchCondition + `
	` + where + `
	GROUP BY items.id
	` + having + `
	ORDER BY ` + orderBy
}

func scanItem(scanner rowScanner) (Item, error) {
	var item Item
	var shelfLife, freezerLife sql.NullInt64
	var nextExpiration, oldestFrozenOn sql.NullString
	err := scanner.Scan(
		&item.ID, &item.Name, &item.Unit, &item.Category,
		&shelfLife, &freezerLife,
		&item.CreatedAt, &item.UpdatedAt,
		&item.TotalQuantity, &nextExpiration, &oldestFrozenOn,
	)
	if err != nil {
		return Item{}, err
	}
	item.ShelfLifeDays = intPointer(shelfLife)
	item.FreezerLifeDays = intPointer(freezerLife)
	item.TotalQuantity = roundQuantity(item.TotalQuantity)
	item.NextExpiration = nextExpiration.String
	item.OldestFrozenOn = oldestFrozenOn.String
	return item, nil
}

func (store *Store) ListItems(ctx context.Context, filter ItemFilter) ([]Item, error) {
	orderBy := `items.name COLLATE NOCASE`
	if filter.SortByExpiration {
		orderBy = `next_expiration IS NULL, next_expiration, items.name COLLATE NOCASE`
	}
	query := itemQuery(
		`AND (?1 = '' OR batches.location = ?1)`,
		``,
		`HAVING ?1 = '' OR COUNT(batches.id) > 0`,
		orderBy,
	)

	rows, err := store.sqlDB.QueryContext(ctx, query, filter.Location)
	if err != nil {
		return nil, fmt.Errorf("query items: %w", err)
	}
	defer rows.Close()

	items := []Item{}
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate items: %w", err)
	}
	return items, nil
}

// GetItem returns an item with its batches.
func (store *Store) GetItem(ctx context.Context, id int64) (Item, error) {
	return getItem(ctx, store.sqlDB, `WHERE items.id = ?`, id)
}

// GetItemByName returns an item (matched case-insensitively) with its batches.
func (store *Store) GetItemByName(ctx context.Context, name string) (Item, error) {
	return getItem(ctx, store.sqlDB, `WHERE items.name = ?`, name)
}

func getItem(ctx context.Context, database queryer, where string, arg any) (Item, error) {
	item, err := scanItem(database.QueryRowContext(ctx, itemQuery(``, where, ``, `items.id`), arg))
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, fmt.Errorf("%w: item %v", ErrNotFound, arg)
	}
	if err != nil {
		return Item{}, fmt.Errorf("get item: %w", err)
	}

	item.Batches, err = listBatches(ctx, database, `WHERE batches.item_id = ?`, item.ID)
	if err != nil {
		return Item{}, err
	}
	return item, nil
}

func (store *Store) UpdateItem(ctx context.Context, id int64, update ItemUpdate, now time.Time) (Item, error) {
	var assignments []string
	var args []any
	if update.Name != nil {
		assignments = append(assignments, `name = ?`)
		args = append(args, *update.Name)
	}
	if update.Unit != nil {
		assignments = append(assignments, `unit = ?`)
		args = append(args, *update.Unit)
	}
	if update.Category != nil {
		assignments = append(assignments, `category = ?`)
		args = append(args, *update.Category)
	}
	if update.ShelfLifeDays != nil {
		assignments = append(assignments, `shelf_life_days = ?`)
		args = append(args, daysOrNull(*update.ShelfLifeDays))
	}
	if update.FreezerLifeDays != nil {
		assignments = append(assignments, `freezer_life_days = ?`)
		args = append(args, daysOrNull(*update.FreezerLifeDays))
	}
	assignments = append(assignments, `updated_at = ?`)
	args = append(args, timestamp(now), id)

	result, err := store.sqlDB.ExecContext(ctx,
		`UPDATE items SET `+strings.Join(assignments, ", ")+` WHERE id = ?`,
		args...,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return Item{}, fmt.Errorf("%w: %q", ErrDuplicateItem, *update.Name)
		}
		return Item{}, fmt.Errorf("update item: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Item{}, fmt.Errorf("update item: %w", err)
	} else if affected == 0 {
		return Item{}, fmt.Errorf("%w: item %d", ErrNotFound, id)
	}
	return store.GetItem(ctx, id)
}

// DeleteItem removes an item and its batches. Its stock_events history is kept.
func (store *Store) DeleteItem(ctx context.Context, id int64) error {
	result, err := store.sqlDB.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete item: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete item: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: item %d", ErrNotFound, id)
	}
	return nil
}

func daysOrNull(days int) any {
	if days == 0 {
		return nil
	}
	return days
}
