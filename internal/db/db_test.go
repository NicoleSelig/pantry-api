package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// testNow is a fixed clock so dates in tests are predictable.
var testNow = time.Date(2026, time.December, 5, 12, 0, 0, 0, time.Local)

func openTestStore(test *testing.T) *Store {
	test.Helper()

	ctx := context.Background()
	dbPath := filepath.Join(test.TempDir(), "test_pantry.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		test.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	test.Cleanup(func() {
		if err := store.Close(); err != nil {
			test.Errorf("Close() failed: %v", err)
		}
	})
	return store
}

func restock(test *testing.T, store *Store, lines ...RestockLine) []Batch {
	test.Helper()
	batches, err := store.Restock(context.Background(), lines, testNow)
	if err != nil {
		test.Fatalf("Restock(%+v) failed: %v", lines, err)
	}
	return batches
}

func cents(value int64) *int64 { return &value }
func days(value int) *int      { return &value }

func TestOpenCreatesSchemaAndPragmas(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test)

	for _, table := range []string{"items", "batches", "stock_events"} {
		var name string
		err := store.sqlDB.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
		if err != nil {
			test.Errorf("table %q missing: %v", table, err)
		}
	}

	var version int
	if err := store.sqlDB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		test.Fatalf("query user_version: %v", err)
	}
	if version != len(migrations) {
		test.Errorf("user_version = %d, want %d", version, len(migrations))
	}

	var journalMode string
	var busyTimeout, foreignKeys int
	if err := store.sqlDB.QueryRowContext(ctx, `PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		test.Fatalf("query journal_mode: %v", err)
	}
	if journalMode != "wal" {
		test.Errorf("journal_mode = %q, want %q", journalMode, "wal")
	}
	if err := store.sqlDB.QueryRowContext(ctx, `PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		test.Fatalf("query busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		test.Errorf("busy_timeout = %d, want %d", busyTimeout, 5000)
	}
	if err := store.sqlDB.QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&foreignKeys); err != nil {
		test.Fatalf("query foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		test.Errorf("foreign_keys = %d, want %d", foreignKeys, 1)
	}
}

func TestOpenMigratesOldSchema(test *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(test.TempDir(), "old.db")

	// Build a database with the original single-table schema.
	oldDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		test.Fatalf("open old db: %v", err)
	}
	if _, err := oldDB.ExecContext(ctx, `CREATE TABLE pantry_items (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		test.Fatalf("create old table: %v", err)
	}
	oldDB.Close()

	store, err := Open(ctx, dbPath)
	if err != nil {
		test.Fatalf("Open() failed: %v", err)
	}

	var count int
	if err := store.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE name = 'pantry_items'`).Scan(&count); err != nil {
		test.Fatalf("query sqlite_master: %v", err)
	}
	if count != 0 {
		test.Error("old pantry_items table was not dropped")
	}

	// Opening again must not re-run the migration.
	store.Close()
	reopened, err := Open(ctx, dbPath)
	if err != nil {
		test.Fatalf("second Open() failed: %v", err)
	}
	reopened.Close()
}

func TestRestock(test *testing.T) {
	ctx := context.Background()

	test.Run("creates the item with defaults and a batch", func(test *testing.T) {
		store := openTestStore(test)
		batches := restock(test, store, RestockLine{Name: "Rice", Quantity: 2})

		batch := batches[0]
		if batch.ItemName != "Rice" || batch.Unit != "count" || batch.Location != LocationPantry {
			test.Errorf("batch = %+v", batch)
		}
		if batch.PurchasedOn != "2026-12-05" {
			test.Errorf("PurchasedOn = %q, want today", batch.PurchasedOn)
		}
		if batch.ExpirationDate != "" {
			test.Errorf("ExpirationDate = %q, want none", batch.ExpirationDate)
		}

		item, err := store.GetItemByName(ctx, "rice")
		if err != nil {
			test.Fatalf("GetItemByName failed: %v", err)
		}
		if item.Category != "general" || item.TotalQuantity != 2 {
			test.Errorf("item = %+v", item)
		}
	})

	test.Run("adds a new batch to an existing item", func(test *testing.T) {
		store := openTestStore(test)
		restock(test, store, RestockLine{Name: "Milk", Quantity: 1, Unit: "carton", ExpirationDate: "2026-12-10"})
		restock(test, store, RestockLine{Name: "milk", Quantity: 2, Unit: "Carton", ExpirationDate: "2026-12-20"})

		item, err := store.GetItemByName(ctx, "Milk")
		if err != nil {
			test.Fatalf("GetItemByName failed: %v", err)
		}
		if item.TotalQuantity != 3 || len(item.Batches) != 2 {
			test.Fatalf("total = %v, batches = %d; want 3 and 2", item.TotalQuantity, len(item.Batches))
		}
		if item.NextExpiration != "2026-12-10" {
			test.Errorf("NextExpiration = %q, want 2026-12-10", item.NextExpiration)
		}
	})

	test.Run("rejects a different unit and saves nothing", func(test *testing.T) {
		store := openTestStore(test)
		restock(test, store, RestockLine{Name: "Flour", Quantity: 1, Unit: "kg"})

		_, err := store.Restock(ctx, []RestockLine{
			{Name: "Sugar", Quantity: 1},
			{Name: "Flour", Quantity: 500, Unit: "g"},
		}, testNow)
		if !errors.Is(err, ErrUnitMismatch) {
			test.Fatalf("err = %v, want ErrUnitMismatch", err)
		}
		if _, err := store.GetItemByName(ctx, "Sugar"); !errors.Is(err, ErrNotFound) {
			test.Errorf("Sugar should have been rolled back, got err = %v", err)
		}
	})

	test.Run("estimates expiration from shelf life", func(test *testing.T) {
		store := openTestStore(test)
		batches := restock(test, store, RestockLine{Name: "Spinach", Quantity: 1, Location: LocationFridge, ShelfLifeDays: days(5)})

		if batches[0].ExpirationDate != "2026-12-10" || !batches[0].ExpirationEstimated {
			test.Errorf("expiration = %q estimated=%v, want 2026-12-10 estimated", batches[0].ExpirationDate, batches[0].ExpirationEstimated)
		}
	})

	test.Run("freezer batches expire after the freezer life", func(test *testing.T) {
		store := openTestStore(test)
		batches := restock(test, store,
			RestockLine{Name: "Ground beef", Quantity: 3, Unit: "lb", Location: LocationFreezer, FreezerLifeDays: days(120)},
			RestockLine{Name: "Pork chops", Quantity: 2, Unit: "lb", Location: LocationFreezer, FrozenOn: "2026-11-01"},
		)

		beef := batches[0]
		if beef.FrozenOn != "2026-12-05" || beef.ExpirationDate != "2027-04-04" || !beef.ExpirationEstimated {
			test.Errorf("beef = %+v, want frozen today, expiring 2027-04-04", beef)
		}
		pork := batches[1] // no freezer life set: DefaultFreezerLifeDays from the frozen date
		if pork.FrozenOn != "2026-11-01" || pork.ExpirationDate != "2027-04-30" {
			test.Errorf("pork = %+v, want frozen 2026-11-01, expiring 2027-04-30", pork)
		}
	})
}

func TestConsume(test *testing.T) {
	ctx := context.Background()

	test.Run("takes from the soonest-expiring batch first", func(test *testing.T) {
		store := openTestStore(test)
		restock(test, store,
			RestockLine{Name: "Milk", Quantity: 1, ExpirationDate: "2026-12-20"},
			RestockLine{Name: "Milk", Quantity: 1, ExpirationDate: "2026-12-08"},
		)

		results, err := store.Consume(ctx, []UseLine{{Name: "milk", Quantity: 1.5}}, testNow)
		if err != nil {
			test.Fatalf("Consume failed: %v", err)
		}
		if results[0].Removed != 1.5 || results[0].Remaining != 0.5 || results[0].ShortBy != 0 {
			test.Errorf("result = %+v", results[0])
		}

		item, _ := store.GetItemByName(ctx, "Milk")
		if len(item.Batches) != 1 || item.Batches[0].ExpirationDate != "2026-12-20" || item.Batches[0].Quantity != 0.5 {
			test.Errorf("batches = %+v, want only the Dec 20 batch with 0.5 left", item.Batches)
		}
	})

	test.Run("using more than you have removes what there is", func(test *testing.T) {
		store := openTestStore(test)
		restock(test, store, RestockLine{Name: "Rice", Quantity: 0.6, Unit: "kg"})

		results, err := store.Consume(ctx, []UseLine{{Name: "Rice", Quantity: 1}}, testNow)
		if err != nil {
			test.Fatalf("Consume failed: %v", err)
		}
		if results[0].Removed != 0.6 || results[0].ShortBy != 0.4 || results[0].Remaining != 0 {
			test.Errorf("result = %+v, want removed 0.6, short by 0.4", results[0])
		}

		item, err := store.GetItemByName(ctx, "Rice")
		if err != nil {
			test.Fatalf("item should still exist at 0: %v", err)
		}
		if item.TotalQuantity != 0 || len(item.Batches) != 0 {
			test.Errorf("item = %+v, want empty", item)
		}
	})

	test.Run("location limits which batches are used", func(test *testing.T) {
		store := openTestStore(test)
		restock(test, store,
			RestockLine{Name: "Chicken thighs", Quantity: 1, Unit: "lb", Location: LocationFridge, ExpirationDate: "2026-12-06"},
			RestockLine{Name: "Chicken thighs", Quantity: 2, Unit: "lb", Location: LocationFreezer},
		)

		if _, err := store.Consume(ctx, []UseLine{{Name: "Chicken thighs", Quantity: 1, Location: LocationFreezer}}, testNow); err != nil {
			test.Fatalf("Consume failed: %v", err)
		}
		freezer, _ := store.ListItems(ctx, ItemFilter{Location: LocationFreezer})
		fridge, _ := store.ListItems(ctx, ItemFilter{Location: LocationFridge})
		if freezer[0].TotalQuantity != 1 || fridge[0].TotalQuantity != 1 {
			test.Errorf("freezer = %v, fridge = %v; want 1 and 1", freezer[0].TotalQuantity, fridge[0].TotalQuantity)
		}
	})

	test.Run("unknown item fails the whole request", func(test *testing.T) {
		store := openTestStore(test)
		restock(test, store, RestockLine{Name: "Eggs", Quantity: 12})

		_, err := store.Consume(ctx, []UseLine{{Name: "Eggs", Quantity: 2}, {Name: "Saffron", Quantity: 1}}, testNow)
		if !errors.Is(err, ErrNotFound) {
			test.Fatalf("err = %v, want ErrNotFound", err)
		}
		item, _ := store.GetItemByName(ctx, "Eggs")
		if item.TotalQuantity != 12 {
			test.Errorf("eggs = %v, want 12 (rolled back)", item.TotalQuantity)
		}
	})
}

func TestDiscardAndWasteReport(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test)
	batches := restock(test, store,
		RestockLine{Name: "Ground beef", Quantity: 4, Unit: "lb", Location: LocationFreezer, PriceCents: cents(1200)},
		RestockLine{Name: "Spinach", Quantity: 1, Unit: "bag", Location: LocationFridge},
	)

	results, err := store.Discard(ctx, []DiscardLine{
		{Name: "Ground beef", Quantity: 1, Reason: "freezer_burn"},
		{BatchID: batches[1].ID, Reason: "spoiled"}, // whole batch
	}, testNow)
	if err != nil {
		test.Fatalf("Discard failed: %v", err)
	}
	if results[0].CostCents == nil || *results[0].CostCents != 300 {
		test.Errorf("beef cost = %v, want 300 cents (1 of 4 lb at $12)", results[0].CostCents)
	}
	if results[1].Removed != 1 || results[1].CostCents != nil {
		test.Errorf("spinach result = %+v, want 1 removed with unknown cost", results[1])
	}

	// Consumption is not waste.
	if _, err := store.Consume(ctx, []UseLine{{Name: "Ground beef", Quantity: 1}}, testNow); err != nil {
		test.Fatalf("Consume failed: %v", err)
	}

	report, err := store.WasteReport(ctx, "2026-12-01", "2026-12-31")
	if err != nil {
		test.Fatalf("WasteReport failed: %v", err)
	}
	if report.TotalCostCents != 300 || report.UnknownCostCount != 1 || len(report.Lines) != 2 {
		test.Fatalf("report = %+v", report)
	}
	if report.Lines[0].ItemName != "Ground beef" || report.Lines[0].Reason != "freezer_burn" || report.Lines[0].Quantity != 1 {
		test.Errorf("first line = %+v", report.Lines[0])
	}

	empty, err := store.WasteReport(ctx, "2027-01-01", "2027-01-31")
	if err != nil {
		test.Fatalf("WasteReport failed: %v", err)
	}
	if len(empty.Lines) != 0 {
		test.Errorf("January report has %d lines, want 0", len(empty.Lines))
	}
}

func TestListItems(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test)

	items, err := store.ListItems(ctx, ItemFilter{})
	if err != nil {
		test.Fatalf("ListItems failed: %v", err)
	}
	if items == nil || len(items) != 0 {
		test.Fatalf("items = %#v, want empty non-nil slice", items)
	}

	restock(test, store,
		RestockLine{Name: "zucchini", Quantity: 1, Location: LocationFridge, ExpirationDate: "2026-12-07"},
		RestockLine{Name: "Apples", Quantity: 1, Location: LocationFridge, ExpirationDate: "2026-12-15"},
		RestockLine{Name: "oats", Quantity: 1},
		RestockLine{Name: "Bacon", Quantity: 1, Unit: "lb", Location: LocationFreezer},
	)

	byName, _ := store.ListItems(ctx, ItemFilter{})
	assertNames(test, byName, "Apples", "Bacon", "oats", "zucchini")

	byExpiration, _ := store.ListItems(ctx, ItemFilter{SortByExpiration: true})
	assertNames(test, byExpiration, "zucchini", "Apples", "Bacon", "oats")

	freezer, _ := store.ListItems(ctx, ItemFilter{Location: LocationFreezer})
	assertNames(test, freezer, "Bacon")
	if freezer[0].OldestFrozenOn != "2026-12-05" {
		test.Errorf("OldestFrozenOn = %q, want 2026-12-05", freezer[0].OldestFrozenOn)
	}
}

func assertNames(test *testing.T, items []Item, want ...string) {
	test.Helper()
	if len(items) != len(want) {
		test.Fatalf("got %d items, want %d (%v)", len(items), len(want), want)
	}
	for index, name := range want {
		if items[index].Name != name {
			test.Errorf("items[%d] = %q, want %q", index, items[index].Name, name)
		}
	}
}

func TestExpiringBatches(test *testing.T) {
	store := openTestStore(test)
	restock(test, store,
		RestockLine{Name: "Yogurt", Quantity: 1, ExpirationDate: "2026-12-01"}, // already expired
		RestockLine{Name: "Milk", Quantity: 1, ExpirationDate: "2026-12-07"},
		RestockLine{Name: "Cheese", Quantity: 1, ExpirationDate: "2027-01-15"},
		RestockLine{Name: "Salt", Quantity: 1},
	)

	batches, err := store.ExpiringBatches(context.Background(), "2026-12-08")
	if err != nil {
		test.Fatalf("ExpiringBatches failed: %v", err)
	}
	if len(batches) != 2 || batches[0].ItemName != "Yogurt" || batches[1].ItemName != "Milk" {
		test.Errorf("batches = %+v, want Yogurt then Milk", batches)
	}
}

func TestUpdateItem(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test)
	restock(test, store, RestockLine{Name: "Beans", Quantity: 1}, RestockLine{Name: "Rice", Quantity: 1})
	beans, _ := store.GetItemByName(ctx, "Beans")

	newName, category := "Black beans", "canned"
	updated, err := store.UpdateItem(ctx, beans.ID, ItemUpdate{Name: &newName, Category: &category, ShelfLifeDays: days(700)}, testNow)
	if err != nil {
		test.Fatalf("UpdateItem failed: %v", err)
	}
	if updated.Name != "Black beans" || updated.Category != "canned" || updated.ShelfLifeDays == nil || *updated.ShelfLifeDays != 700 {
		test.Errorf("updated = %+v", updated)
	}

	cleared, err := store.UpdateItem(ctx, beans.ID, ItemUpdate{ShelfLifeDays: days(0)}, testNow)
	if err != nil {
		test.Fatalf("UpdateItem failed: %v", err)
	}
	if cleared.ShelfLifeDays != nil {
		test.Errorf("ShelfLifeDays = %v, want cleared", *cleared.ShelfLifeDays)
	}

	duplicate := "rice"
	if _, err := store.UpdateItem(ctx, beans.ID, ItemUpdate{Name: &duplicate}, testNow); !errors.Is(err, ErrDuplicateItem) {
		test.Errorf("rename to existing name: err = %v, want ErrDuplicateItem", err)
	}
	if _, err := store.UpdateItem(ctx, 9999, ItemUpdate{Category: &category}, testNow); !errors.Is(err, ErrNotFound) {
		test.Errorf("missing item: err = %v, want ErrNotFound", err)
	}
}

func TestDeleteItemKeepsHistory(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test)
	restock(test, store, RestockLine{Name: "Tofu", Quantity: 2})
	if _, err := store.Discard(ctx, []DiscardLine{{Name: "Tofu", Quantity: 1, Reason: "expired"}}, testNow); err != nil {
		test.Fatalf("Discard failed: %v", err)
	}
	tofu, _ := store.GetItemByName(ctx, "Tofu")

	if err := store.DeleteItem(ctx, tofu.ID); err != nil {
		test.Fatalf("DeleteItem failed: %v", err)
	}
	if err := store.DeleteItem(ctx, tofu.ID); !errors.Is(err, ErrNotFound) {
		test.Errorf("second delete: err = %v, want ErrNotFound", err)
	}

	var batchCount int
	store.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM batches`).Scan(&batchCount)
	if batchCount != 0 {
		test.Errorf("%d batches left, want 0", batchCount)
	}
	report, _ := store.WasteReport(ctx, "2026-12-01", "2026-12-31")
	if len(report.Lines) != 1 || report.Lines[0].ItemName != "Tofu" {
		test.Errorf("waste history lost: %+v", report)
	}
}

func TestUpdateBatch(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test)
	batch := restock(test, store, RestockLine{Name: "Eggs", Quantity: 12, ShelfLifeDays: days(21)})[0]

	quantity, expiration := 9.0, "2026-12-20"
	updated, err := store.UpdateBatch(ctx, batch.ID, BatchUpdate{Quantity: &quantity, ExpirationDate: &expiration}, testNow)
	if err != nil {
		test.Fatalf("UpdateBatch failed: %v", err)
	}
	if updated.Quantity != 9 || updated.ExpirationDate != "2026-12-20" || updated.ExpirationEstimated {
		test.Errorf("updated = %+v", updated)
	}

	zero := 0.0
	removed, err := store.UpdateBatch(ctx, batch.ID, BatchUpdate{Quantity: &zero}, testNow)
	if err != nil {
		test.Fatalf("UpdateBatch to 0 failed: %v", err)
	}
	if removed.Quantity != 0 {
		test.Errorf("Quantity = %v, want 0", removed.Quantity)
	}
	if _, err := store.UpdateBatch(ctx, batch.ID, BatchUpdate{Quantity: &quantity}, testNow); !errors.Is(err, ErrNotFound) {
		test.Errorf("batch should be gone: err = %v", err)
	}
}
