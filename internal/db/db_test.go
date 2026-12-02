package db

import (
	"context"
	"path/filepath"
	"testing"
)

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

func TestThatOpenCreatesPantryItemsTable(test *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(test.TempDir(), "test_pantry.db")

	store, err := Open(ctx, dbPath)
	if err != nil {
		test.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			test.Errorf("Close() failed: %v", err)
		}
	}()

	var tableName string
	err = store.sqlDB.QueryRowContext(
		ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'pantry_items'`, 
	).Scan(&tableName)
	if err != nil {
		test.Fatalf("query sqlite_master failed: %v", err)
	}
	if tableName != "pantry_items" {
		test.Fatalf("expected table pantry_items, got %q", tableName)
	}

	var journalMode string
	var busyTimeout int
	var foreignKeys int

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

func TestCreateItem(test * testing.T) {
	ctx := context.Background()

	tests := []struct {
		name string
		seedName string
		input PantryItem
		wantErr bool
		wantUnit string
		wantCat string
		wantName string
	}{
		{
			name: "creates item with explicit fields",
			input: PantryItem{
				Name: "Olive Oil",
				Quantity: 1.5,
				Unit: "bottles",
				Category: "oils",
				ExpirationDate: "2027-06-01",
			},
			wantName: "Olive Oil",
			wantUnit: "bottles",
			wantCat: "oils",
		},
		{
			name: "applies defaults and trims whitespace",
			input: PantryItem{
				Name: " Basmati Rice ",
				Quantity: 5,
			},
			wantName: "Basmati Rice",
			wantUnit: "count",
			wantCat: "general",
		},
		{
			name: "rejects a blank name",
			input: PantryItem{
				Name: "  ",
				Quantity: 1,
			},
			wantErr: true,
		},
		{
			name: "rejects duplicate name case-insensitivity",
			seedName: "Black Beans",
			input: PantryItem{
				Name: "black beans",
				Quantity: 2,
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		test.Run(tc.name, func(t *testing.T){
			store := openTestStore(t)

			if tc.seedName != "" {
				if _, err := store.CreateItem(ctx, PantryItem{
					Name: tc.seedName,
					Quantity: 1,
				}); err != nil {
					t.Fatalf("seed CreateItem(%q) failed: %v", tc.seedName, err)
				}
			}

			got, err := store.CreateItem(ctx, tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("CreateItem(%+v) failed: %v", tc.input, err)
				}
				return
			}
			if got.ID == 0 {
				t.Error("expected non-zero ID")
			}
			if got.UpdatedAt == "" {
				t.Error("expected non-empty UpdatedAt")
			}
			if got.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", got.Name, tc.wantName)
			}
			if got.Unit != tc.wantUnit {
				t.Errorf("Unit = %q, want %q", got.Unit, tc.wantUnit)
			}
			if got.Category != tc.wantCat {
				t.Errorf("Category = %q, want %q", got.Category, tc.wantCat)
			}
		})
	}
}

func TestListItems(t *testing.T) {
	ctx := context.Background()

	t.Run("empty store returns no items", func(t *testing.T) {
		store := openTestStore(t)

		items, err :=store.ListItems(ctx)
		if err != nil {
			t.Fatalf("ListItems() failed: %v", err)
		}
		if len(items) != 0 {
			t.Fatalf("len(items) = %d, want 0", len(items))
		}
	})

	t.Run("returns items sorted case-sensitively by name", func(t *testing.T){
		store := openTestStore(t)

		names := []string{"zucchini", "Apples", "oats", "Bananas"}
		for _, n := range names {
			if _, err := store.CreateItem(ctx, PantryItem{Name: n, Quantity: 1}); err != nil {
				t.Fatalf("CreateItem(%q) failed: %v", n, err)
			}
		}

		items, err := store.ListItems(ctx)
		if err != nil {
			t.Fatalf("ListItems() failed: %v", err)
		}

		wantOrder := []string{"Apples", "Bananas", "oats", "zucchini"}
		if len(items) != len(wantOrder) {
			t.Fatalf("len(items) = %d, want %d", len(items), len(wantOrder))
		}
		for i, want := range wantOrder {
			if items[i].Name != want {
				t.Errorf("items[%d].Name = %q want %q", i, items[i].Name, want)
			}
		}
	})
}