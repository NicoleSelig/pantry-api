package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Batch is one purchase of an item: how much is left, where it is and when it
// expires. A batch is deleted once it is used up; stock_events keeps the history.
type Batch struct {
	ID                  int64   `json:"id"`
	ItemID              int64   `json:"item_id"`
	ItemName            string  `json:"item_name"`
	Unit                string  `json:"unit"`
	Quantity            float64 `json:"quantity"`
	InitialQuantity     float64 `json:"initial_quantity"`
	Location            string  `json:"location"`
	PurchasedOn         string  `json:"purchased_on"`
	FrozenOn            string  `json:"frozen_on,omitempty"`
	ExpirationDate      string  `json:"expiration_date,omitempty"`
	ExpirationEstimated bool    `json:"expiration_estimated"`
	PriceCents          *int64  `json:"price_cents,omitempty"`
	CreatedAt           string  `json:"created_at"`
}

// RestockLine adds a batch, creating the item first if it doesn't exist.
type RestockLine struct {
	Name           string  `json:"name"`
	Quantity       float64 `json:"quantity"`
	Unit           string  `json:"unit,omitempty"`
	Category       string  `json:"category,omitempty"`
	Location       string  `json:"location,omitempty"`
	PurchasedOn    string  `json:"purchased_on,omitempty"`
	ExpirationDate string  `json:"expiration_date,omitempty"`
	FrozenOn       string  `json:"frozen_on,omitempty"`
	PriceCents     *int64  `json:"price_cents,omitempty"`
	// Saved on the item when given, and used to estimate expiration dates.
	ShelfLifeDays   *int `json:"shelf_life_days,omitempty"`
	FreezerLifeDays *int `json:"freezer_life_days,omitempty"`
}

// UseLine takes an amount of an item, soonest-expiring batch first.
type UseLine struct {
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
	// Location, if set, takes only from batches in that location.
	Location string `json:"location,omitempty"`
}

// DiscardLine throws food away. Give BatchID to discard from one batch
// (Quantity 0 means the whole batch), or Name and Quantity to discard
// soonest-expiring first.
type DiscardLine struct {
	Name     string  `json:"name,omitempty"`
	BatchID  int64   `json:"batch_id,omitempty"`
	Quantity float64 `json:"quantity,omitempty"`
	Location string  `json:"location,omitempty"`
	Reason   string  `json:"reason"`
	Note     string  `json:"note,omitempty"`
}

// UseResult reports what a consume or discard line actually did. Asking for
// more than is on hand removes what there is; ShortBy says how much was missing.
type UseResult struct {
	ItemID    int64   `json:"item_id"`
	Name      string  `json:"name"`
	Unit      string  `json:"unit"`
	Requested float64 `json:"requested"`
	Removed   float64 `json:"removed"`
	ShortBy   float64 `json:"short_by,omitempty"`
	Remaining float64 `json:"remaining"`
	// CostCents is the price of what was removed, from batches with a known price.
	CostCents *int64 `json:"cost_cents,omitempty"`
}

// BatchUpdate corrects a batch. Nil fields are left alone. Quantity 0 removes
// the batch; an empty ExpirationDate clears it.
type BatchUpdate struct {
	Quantity       *float64 `json:"quantity,omitempty"`
	ExpirationDate *string  `json:"expiration_date,omitempty"`
	Note           string   `json:"note,omitempty"`
}

// quantityEpsilon absorbs floating-point noise: 0.1 + 0.2 is not exactly 0.3.
const quantityEpsilon = 1e-9

// roundQuantity keeps quantities to 4 decimal places so repeated arithmetic
// doesn't leave values like 0.30000000000000004.
func roundQuantity(quantity float64) float64 {
	return math.Round(quantity*10000) / 10000
}

const batchSelect = `
	SELECT batches.id, batches.item_id, items.name, items.unit,
		batches.quantity, batches.initial_quantity, batches.location,
		batches.purchased_on, batches.frozen_on, batches.expiration_date,
		batches.expiration_estimated, batches.price_cents, batches.created_at
	FROM batches
	JOIN items ON items.id = batches.item_id `

// oldestFirst orders batches the way you'd want to use them up: soonest
// expiration first, batches with no date last, then oldest purchase or freeze.
const oldestFirst = `
	ORDER BY batches.expiration_date IS NULL, batches.expiration_date,
		COALESCE(batches.frozen_on, batches.purchased_on), batches.id`

func scanBatch(scanner rowScanner) (Batch, error) {
	var batch Batch
	var frozenOn, expirationDate sql.NullString
	var priceCents sql.NullInt64
	err := scanner.Scan(
		&batch.ID, &batch.ItemID, &batch.ItemName, &batch.Unit,
		&batch.Quantity, &batch.InitialQuantity, &batch.Location,
		&batch.PurchasedOn, &frozenOn, &expirationDate,
		&batch.ExpirationEstimated, &priceCents, &batch.CreatedAt,
	)
	if err != nil {
		return Batch{}, err
	}
	batch.FrozenOn = frozenOn.String
	batch.ExpirationDate = expirationDate.String
	batch.PriceCents = int64Pointer(priceCents)
	return batch, nil
}

func listBatches(ctx context.Context, database queryer, where string, args ...any) ([]Batch, error) {
	rows, err := database.QueryContext(ctx, batchSelect+where+oldestFirst, args...)
	if err != nil {
		return nil, fmt.Errorf("query batches: %w", err)
	}
	defer rows.Close()

	batches := []Batch{}
	for rows.Next() {
		batch, err := scanBatch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan batch: %w", err)
		}
		batches = append(batches, batch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batches: %w", err)
	}
	return batches, nil
}

func getBatch(ctx context.Context, database queryer, id int64) (Batch, error) {
	batch, err := scanBatch(database.QueryRowContext(ctx, batchSelect+`WHERE batches.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Batch{}, fmt.Errorf("%w: batch %d", ErrNotFound, id)
	}
	if err != nil {
		return Batch{}, fmt.Errorf("get batch: %w", err)
	}
	return batch, nil
}

// ExpiringBatches lists batches expiring on or before the given date,
// including ones already past it, soonest first.
func (store *Store) ExpiringBatches(ctx context.Context, through string) ([]Batch, error) {
	return listBatches(ctx, store.sqlDB,
		`WHERE batches.expiration_date IS NOT NULL AND batches.expiration_date <= ?`, through)
}

// stockEvent is one row of stock_events.
type stockEvent struct {
	ItemID     int64
	ItemName   string
	Unit       string
	BatchID    int64
	Kind       string
	Quantity   float64
	Reason     string
	Note       string
	CostCents  *int64
	OccurredOn string
	CreatedAt  string
}

func insertEvent(ctx context.Context, tx *sql.Tx, event stockEvent) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO stock_events
			(item_id, item_name, unit, batch_id, kind, quantity, reason, note, cost_cents, occurred_on, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.ItemID, event.ItemName, event.Unit, event.BatchID, event.Kind,
		roundQuantity(event.Quantity), nullIfEmpty(event.Reason), nullIfEmpty(event.Note),
		event.CostCents, event.OccurredOn, event.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("record %s event: %w", event.Kind, err)
	}
	return nil
}

func lineError(index int, name string, err error) error {
	if name == "" {
		return fmt.Errorf("line %d: %w", index+1, err)
	}
	return fmt.Errorf("line %d (%q): %w", index+1, name, err)
}

// Restock adds one batch per line in a single transaction: if any line fails,
// nothing is saved.
func (store *Store) Restock(ctx context.Context, lines []RestockLine, now time.Time) ([]Batch, error) {
	var batchIDs []int64
	err := store.inTx(ctx, func(tx *sql.Tx) error {
		for index, line := range lines {
			batchID, err := restockLine(ctx, tx, line, now)
			if err != nil {
				return lineError(index, line.Name, err)
			}
			batchIDs = append(batchIDs, batchID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	batches := make([]Batch, 0, len(batchIDs))
	for _, batchID := range batchIDs {
		batch, err := getBatch(ctx, store.sqlDB, batchID)
		if err != nil {
			return nil, err
		}
		batches = append(batches, batch)
	}
	return batches, nil
}

func restockLine(ctx context.Context, tx *sql.Tx, line RestockLine, now time.Time) (int64, error) {
	createdAt := timestamp(now)
	today := now.Format(DateLayout)

	item, err := findOrCreateItem(ctx, tx, line, createdAt)
	if err != nil {
		return 0, err
	}

	purchasedOn := line.PurchasedOn
	if purchasedOn == "" {
		purchasedOn = today
	}
	location := line.Location
	if location == "" {
		location = LocationPantry
	}
	frozenOn, expirationDate, estimated, err := batchDates(item, line, location, purchasedOn)
	if err != nil {
		return 0, err
	}

	quantity := roundQuantity(line.Quantity)
	result, err := tx.ExecContext(ctx, `
		INSERT INTO batches
			(item_id, quantity, initial_quantity, location, purchased_on, frozen_on,
			 expiration_date, expiration_estimated, price_cents, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ID, quantity, quantity, location, purchasedOn, nullIfEmpty(frozenOn),
		nullIfEmpty(expirationDate), estimated, line.PriceCents, createdAt,
	)
	if err != nil {
		return 0, fmt.Errorf("insert batch: %w", err)
	}
	batchID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("insert batch: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE items SET updated_at = ? WHERE id = ?`, createdAt, item.ID); err != nil {
		return 0, fmt.Errorf("touch item: %w", err)
	}

	err = insertEvent(ctx, tx, stockEvent{
		ItemID: item.ID, ItemName: item.Name, Unit: item.Unit, BatchID: batchID,
		Kind: "restock", Quantity: quantity, CostCents: line.PriceCents,
		OccurredOn: purchasedOn, CreatedAt: createdAt,
	})
	return batchID, err
}

func findOrCreateItem(ctx context.Context, tx *sql.Tx, line RestockLine, createdAt string) (Item, error) {
	item, err := scanItem(tx.QueryRowContext(ctx, itemQuery(``, `WHERE items.name = ?`, ``, `items.id`), line.Name))
	if errors.Is(err, sql.ErrNoRows) {
		return createItem(ctx, tx, line, createdAt)
	}
	if err != nil {
		return Item{}, fmt.Errorf("find item: %w", err)
	}

	if line.Unit != "" && !strings.EqualFold(line.Unit, item.Unit) {
		return Item{}, fmt.Errorf("%w: %q is tracked in %q, got %q", ErrUnitMismatch, item.Name, item.Unit, line.Unit)
	}
	if line.ShelfLifeDays != nil {
		item.ShelfLifeDays = line.ShelfLifeDays
	}
	if line.FreezerLifeDays != nil {
		item.FreezerLifeDays = line.FreezerLifeDays
	}
	if line.ShelfLifeDays != nil || line.FreezerLifeDays != nil {
		_, err := tx.ExecContext(ctx,
			`UPDATE items SET shelf_life_days = ?, freezer_life_days = ? WHERE id = ?`,
			item.ShelfLifeDays, item.FreezerLifeDays, item.ID)
		if err != nil {
			return Item{}, fmt.Errorf("update shelf life: %w", err)
		}
	}
	return item, nil
}

func createItem(ctx context.Context, tx *sql.Tx, line RestockLine, createdAt string) (Item, error) {
	item := Item{
		Name:            line.Name,
		Unit:            line.Unit,
		Category:        line.Category,
		ShelfLifeDays:   line.ShelfLifeDays,
		FreezerLifeDays: line.FreezerLifeDays,
		CreatedAt:       createdAt,
		UpdatedAt:       createdAt,
	}
	if item.Unit == "" {
		item.Unit = "count"
	}
	if item.Category == "" {
		item.Category = "general"
	}

	result, err := tx.ExecContext(ctx, `
		INSERT INTO items (name, unit, category, shelf_life_days, freezer_life_days, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		item.Name, item.Unit, item.Category, item.ShelfLifeDays, item.FreezerLifeDays, createdAt, createdAt,
	)
	if err != nil {
		return Item{}, fmt.Errorf("insert item: %w", err)
	}
	item.ID, err = result.LastInsertId()
	if err != nil {
		return Item{}, fmt.Errorf("insert item: %w", err)
	}
	return item, nil
}

// batchDates works out a new batch's frozen date and expiration date.
//   - Freezer: frozen on the purchase date unless told otherwise. Unless an
//     expiration date is given, it's estimated as frozen date + the item's
//     freezer life (or DefaultFreezerLifeDays).
//   - Elsewhere: the given expiration date, or purchase date + the item's
//     shelf life as an estimate, or none.
func batchDates(item Item, line RestockLine, location, purchasedOn string) (frozenOn, expirationDate string, estimated bool, err error) {
	if location == LocationFreezer {
		frozenOn = line.FrozenOn
		if frozenOn == "" {
			frozenOn = purchasedOn
		}
		if line.ExpirationDate != "" {
			return frozenOn, line.ExpirationDate, false, nil
		}
		freezerLife := DefaultFreezerLifeDays
		if item.FreezerLifeDays != nil {
			freezerLife = *item.FreezerLifeDays
		}
		expirationDate, err = AddDays(frozenOn, freezerLife)
		return frozenOn, expirationDate, true, err
	}

	if line.ExpirationDate != "" {
		return "", line.ExpirationDate, false, nil
	}
	if item.ShelfLifeDays != nil {
		expirationDate, err = AddDays(purchasedOn, *item.ShelfLifeDays)
		return "", expirationDate, true, err
	}
	return "", "", false, nil
}

// Consume records food that was used, soonest-expiring batch first.
func (store *Store) Consume(ctx context.Context, lines []UseLine, now time.Time) ([]UseResult, error) {
	var results []UseResult
	err := store.inTx(ctx, func(tx *sql.Tx) error {
		for index, line := range lines {
			result, err := takeOldestFirst(ctx, tx, line.Name, line.Quantity, line.Location,
				stockEvent{Kind: "consume", OccurredOn: now.Format(DateLayout), CreatedAt: timestamp(now)})
			if err != nil {
				return lineError(index, line.Name, err)
			}
			results = append(results, result)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// Discard records food that was thrown away. The cost of what was discarded
// is worked out from the batch's price.
func (store *Store) Discard(ctx context.Context, lines []DiscardLine, now time.Time) ([]UseResult, error) {
	var results []UseResult
	err := store.inTx(ctx, func(tx *sql.Tx) error {
		for index, line := range lines {
			event := stockEvent{
				Kind: "discard", Reason: line.Reason, Note: line.Note,
				OccurredOn: now.Format(DateLayout), CreatedAt: timestamp(now),
			}
			var result UseResult
			var err error
			if line.BatchID != 0 {
				result, err = discardFromBatch(ctx, tx, line, event)
			} else {
				result, err = takeOldestFirst(ctx, tx, line.Name, line.Quantity, line.Location, event)
			}
			if err != nil {
				return lineError(index, line.Name, err)
			}
			results = append(results, result)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// batchStock is the part of a batch needed to take from it.
type batchStock struct {
	ID              int64
	ItemID          int64
	ItemName        string
	Unit            string
	Quantity        float64
	InitialQuantity float64
	PriceCents      *int64
}

func takeOldestFirst(ctx context.Context, tx *sql.Tx, name string, quantity float64, location string, event stockEvent) (UseResult, error) {
	var item Item
	err := tx.QueryRowContext(ctx, `SELECT id, name, unit FROM items WHERE name = ?`, name).
		Scan(&item.ID, &item.Name, &item.Unit)
	if errors.Is(err, sql.ErrNoRows) {
		return UseResult{}, fmt.Errorf("%w: no item named %q", ErrNotFound, name)
	}
	if err != nil {
		return UseResult{}, fmt.Errorf("find item: %w", err)
	}

	// Read every batch before changing any: the rows must be closed before
	// the transaction runs another statement.
	rows, err := tx.QueryContext(ctx, `
		SELECT batches.id, batches.quantity, batches.initial_quantity, batches.price_cents
		FROM batches
		WHERE batches.item_id = ?1 AND (?2 = '' OR batches.location = ?2)`+oldestFirst,
		item.ID, location)
	if err != nil {
		return UseResult{}, fmt.Errorf("query batches: %w", err)
	}
	var batches []batchStock
	for rows.Next() {
		batch := batchStock{ItemID: item.ID, ItemName: item.Name, Unit: item.Unit}
		var priceCents sql.NullInt64
		if err := rows.Scan(&batch.ID, &batch.Quantity, &batch.InitialQuantity, &priceCents); err != nil {
			rows.Close()
			return UseResult{}, fmt.Errorf("scan batch: %w", err)
		}
		batch.PriceCents = int64Pointer(priceCents)
		batches = append(batches, batch)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return UseResult{}, fmt.Errorf("iterate batches: %w", err)
	}

	result := UseResult{ItemID: item.ID, Name: item.Name, Unit: item.Unit, Requested: quantity}
	stillNeeded := quantity
	for _, batch := range batches {
		if stillNeeded <= quantityEpsilon {
			break
		}
		take := math.Min(stillNeeded, batch.Quantity)
		if err := takeFromBatch(ctx, tx, batch, take, event, &result); err != nil {
			return UseResult{}, err
		}
		stillNeeded -= take
	}
	return finishResult(ctx, tx, result)
}

func discardFromBatch(ctx context.Context, tx *sql.Tx, line DiscardLine, event stockEvent) (UseResult, error) {
	batch := batchStock{ID: line.BatchID}
	var priceCents sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT batches.item_id, items.name, items.unit, batches.quantity, batches.initial_quantity, batches.price_cents
		FROM batches JOIN items ON items.id = batches.item_id
		WHERE batches.id = ?`, line.BatchID).
		Scan(&batch.ItemID, &batch.ItemName, &batch.Unit, &batch.Quantity, &batch.InitialQuantity, &priceCents)
	if errors.Is(err, sql.ErrNoRows) {
		return UseResult{}, fmt.Errorf("%w: batch %d", ErrNotFound, line.BatchID)
	}
	if err != nil {
		return UseResult{}, fmt.Errorf("find batch: %w", err)
	}
	if line.Name != "" && !strings.EqualFold(line.Name, batch.ItemName) {
		return UseResult{}, fmt.Errorf("%w: batch %d belongs to %q, not %q", ErrNotFound, line.BatchID, batch.ItemName, line.Name)
	}
	batch.PriceCents = int64Pointer(priceCents)

	requested := line.Quantity
	if requested == 0 {
		requested = batch.Quantity
	}
	result := UseResult{ItemID: batch.ItemID, Name: batch.ItemName, Unit: batch.Unit, Requested: requested}
	if err := takeFromBatch(ctx, tx, batch, math.Min(requested, batch.Quantity), event, &result); err != nil {
		return UseResult{}, err
	}
	return finishResult(ctx, tx, result)
}

// takeFromBatch removes an amount from a batch (deleting it once empty),
// records the event and adds the amount and cost to result.
func takeFromBatch(ctx context.Context, tx *sql.Tx, batch batchStock, take float64, event stockEvent, result *UseResult) error {
	left := roundQuantity(batch.Quantity - take)
	var err error
	if left <= quantityEpsilon {
		_, err = tx.ExecContext(ctx, `DELETE FROM batches WHERE id = ?`, batch.ID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE batches SET quantity = ? WHERE id = ?`, left, batch.ID)
	}
	if err != nil {
		return fmt.Errorf("update batch %d: %w", batch.ID, err)
	}

	var cost *int64
	if batch.PriceCents != nil {
		cents := int64(math.Round(float64(*batch.PriceCents) * take / batch.InitialQuantity))
		cost = &cents
		if result.CostCents == nil {
			result.CostCents = new(int64)
		}
		*result.CostCents += cents
	}
	result.Removed += take

	event.ItemID, event.ItemName, event.Unit = batch.ItemID, batch.ItemName, batch.Unit
	event.BatchID, event.Quantity, event.CostCents = batch.ID, take, cost
	return insertEvent(ctx, tx, event)
}

// finishResult rounds the amounts and fills in what's left of the item.
func finishResult(ctx context.Context, tx *sql.Tx, result UseResult) (UseResult, error) {
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(quantity), 0) FROM batches WHERE item_id = ?`, result.ItemID).
		Scan(&result.Remaining)
	if err != nil {
		return UseResult{}, fmt.Errorf("total remaining: %w", err)
	}
	result.Requested = roundQuantity(result.Requested)
	result.Removed = roundQuantity(result.Removed)
	result.Remaining = roundQuantity(result.Remaining)
	if shortBy := roundQuantity(result.Requested - result.Removed); shortBy > quantityEpsilon {
		result.ShortBy = shortBy
	}
	return result, nil
}

// UpdateBatch corrects a batch's quantity or expiration date. Quantity changes
// are recorded as "adjust" events. If the quantity is set to 0, the batch is
// removed and returned with Quantity 0.
func (store *Store) UpdateBatch(ctx context.Context, id int64, update BatchUpdate, now time.Time) (Batch, error) {
	var updated Batch
	err := store.inTx(ctx, func(tx *sql.Tx) error {
		batch, err := getBatch(ctx, tx, id)
		if err != nil {
			return err
		}

		if update.ExpirationDate != nil {
			_, err := tx.ExecContext(ctx,
				`UPDATE batches SET expiration_date = ?, expiration_estimated = 0 WHERE id = ?`,
				nullIfEmpty(*update.ExpirationDate), id)
			if err != nil {
				return fmt.Errorf("update expiration date: %w", err)
			}
		}

		if update.Quantity != nil {
			newQuantity := roundQuantity(*update.Quantity)
			if newQuantity <= quantityEpsilon {
				_, err = tx.ExecContext(ctx, `DELETE FROM batches WHERE id = ?`, id)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE batches SET quantity = ? WHERE id = ?`, newQuantity, id)
			}
			if err != nil {
				return fmt.Errorf("update quantity: %w", err)
			}
			err = insertEvent(ctx, tx, stockEvent{
				ItemID: batch.ItemID, ItemName: batch.ItemName, Unit: batch.Unit, BatchID: id,
				Kind: "adjust", Quantity: newQuantity - batch.Quantity, Note: update.Note,
				OccurredOn: now.Format(DateLayout), CreatedAt: timestamp(now),
			})
			if err != nil {
				return err
			}
			if newQuantity <= quantityEpsilon {
				batch.Quantity = 0
				updated = batch
				return nil
			}
		}

		updated, err = getBatch(ctx, tx, id)
		return err
	})
	if err != nil {
		return Batch{}, err
	}
	return updated, nil
}
