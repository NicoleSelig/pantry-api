package pantry

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nicoleselig/pantry-api/internal/db"
)

var testNow = time.Date(2026, time.December, 5, 12, 0, 0, 0, time.Local)

// newTestService wires the service to a real SQLite store in a temp folder,
// with the clock fixed at testNow.
func newTestService(test *testing.T) *Service {
	test.Helper()
	store, err := db.Open(context.Background(), filepath.Join(test.TempDir(), "pantry.db"))
	if err != nil {
		test.Fatalf("db.Open failed: %v", err)
	}
	test.Cleanup(func() { store.Close() })

	service, err := NewService(store)
	if err != nil {
		test.Fatalf("NewService failed: %v", err)
	}
	service.now = func() time.Time { return testNow }
	return service
}

func TestNewServiceRequiresStore(test *testing.T) {
	if _, err := NewService(nil); !errors.Is(err, ErrInvalidInput) {
		test.Fatalf("err = %v, want ErrInvalidInput", err)
	}
}

func TestRestockValidation(test *testing.T) {
	price := int64(-1)
	zeroDays := 0

	tests := []struct {
		name    string
		lines   []db.RestockLine
		wantErr string
	}{
		{"no lines", nil, "at least one line"},
		{"blank name", []db.RestockLine{{Name: "  ", Quantity: 1}}, "name is required"},
		{"zero quantity", []db.RestockLine{{Name: "Rice"}}, "quantity must be greater than 0"},
		{"bad location", []db.RestockLine{{Name: "Rice", Quantity: 1, Location: "garage"}}, "location must be one of"},
		{"bad date", []db.RestockLine{{Name: "Rice", Quantity: 1, ExpirationDate: "12/31/2026"}}, "expiration_date must be a date"},
		{"frozen_on outside freezer", []db.RestockLine{{Name: "Beef", Quantity: 1, FrozenOn: "2026-12-01"}}, "frozen_on only applies to the freezer"},
		{"negative price", []db.RestockLine{{Name: "Rice", Quantity: 1, PriceCents: &price}}, "price_cents cannot be negative"},
		{"zero shelf life", []db.RestockLine{{Name: "Rice", Quantity: 1, ShelfLifeDays: &zeroDays}}, "shelf_life_days must be between 1"},
		{"reports the line number", []db.RestockLine{{Name: "Rice", Quantity: 1}, {Name: "Beans", Quantity: -2}}, "line 2"},
	}
	for _, testCase := range tests {
		test.Run(testCase.name, func(test *testing.T) {
			service := newTestService(test)

			_, err := service.Restock(context.Background(), testCase.lines)
			if !errors.Is(err, ErrInvalidInput) {
				test.Fatalf("err = %v, want ErrInvalidInput", err)
			}
			if !strings.Contains(err.Error(), testCase.wantErr) {
				test.Errorf("err = %q, want it to contain %q", err, testCase.wantErr)
			}

			items, _ := service.ListItems(context.Background(), ListOptions{})
			if len(items) != 0 {
				test.Errorf("invalid request saved %d items", len(items))
			}
		})
	}
}

func TestRestockCleansInput(test *testing.T) {
	service := newTestService(test)

	batches, err := service.Restock(context.Background(), []db.RestockLine{
		{Name: "  Ground beef ", Quantity: 1, Unit: " lb ", Location: " Freezer "},
	})
	if err != nil {
		test.Fatalf("Restock failed: %v", err)
	}
	batch := batches[0]
	if batch.ItemName != "Ground beef" || batch.Unit != "lb" || batch.Location != "freezer" {
		test.Errorf("batch = %+v", batch)
	}
	if batch.FrozenOn != "2026-12-05" {
		test.Errorf("FrozenOn = %q, want the service clock's date", batch.FrozenOn)
	}
}

func TestUnitMismatchIsInvalidInput(test *testing.T) {
	ctx := context.Background()
	service := newTestService(test)
	if _, err := service.Restock(ctx, []db.RestockLine{{Name: "Flour", Quantity: 1, Unit: "kg"}}); err != nil {
		test.Fatalf("Restock failed: %v", err)
	}

	_, err := service.Restock(ctx, []db.RestockLine{{Name: "Flour", Quantity: 500, Unit: "g"}})
	if !errors.Is(err, ErrInvalidInput) {
		test.Fatalf("err = %v, want ErrInvalidInput", err)
	}
}

func TestConsumeAndDiscardValidation(test *testing.T) {
	ctx := context.Background()
	service := newTestService(test)

	if _, err := service.Consume(ctx, []db.UseLine{{Name: "Rice", Quantity: 0}}); !errors.Is(err, ErrInvalidInput) {
		test.Errorf("consume 0: err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.Consume(ctx, []db.UseLine{{Name: "Rice", Quantity: 1}}); !errors.Is(err, ErrNotFound) {
		test.Errorf("consume unknown item: err = %v, want ErrNotFound", err)
	}

	discardTests := []struct {
		name    string
		line    db.DiscardLine
		wantErr string
	}{
		{"neither name nor batch", db.DiscardLine{Quantity: 1, Reason: "expired"}, "give a name or a batch_id"},
		{"name without quantity", db.DiscardLine{Name: "Rice", Reason: "expired"}, "quantity must be greater than 0"},
		{"unknown reason", db.DiscardLine{Name: "Rice", Quantity: 1, Reason: "boredom"}, "reason must be one of"},
	}
	for _, testCase := range discardTests {
		test.Run(testCase.name, func(test *testing.T) {
			_, err := service.Discard(ctx, []db.DiscardLine{testCase.line})
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), testCase.wantErr) {
				test.Errorf("err = %v, want ErrInvalidInput containing %q", err, testCase.wantErr)
			}
		})
	}
}

func TestDiscardDefaultsReasonToOther(test *testing.T) {
	ctx := context.Background()
	service := newTestService(test)
	if _, err := service.Restock(ctx, []db.RestockLine{{Name: "Bread", Quantity: 1}}); err != nil {
		test.Fatalf("Restock failed: %v", err)
	}
	if _, err := service.Discard(ctx, []db.DiscardLine{{Name: "Bread", Quantity: 1}}); err != nil {
		test.Fatalf("Discard failed: %v", err)
	}

	report, err := service.WasteReport(ctx, "", "")
	if err != nil {
		test.Fatalf("WasteReport failed: %v", err)
	}
	if report.From != "2026-11-05" || report.To != "2026-12-05" {
		test.Errorf("period = %s..%s, want the last 30 days", report.From, report.To)
	}
	if len(report.Lines) != 1 || report.Lines[0].Reason != "other" {
		test.Errorf("lines = %+v, want one line with reason other", report.Lines)
	}
}

func TestUpdateItemValidation(test *testing.T) {
	ctx := context.Background()
	service := newTestService(test)
	empty := "  "

	if _, err := service.UpdateItem(ctx, 1, db.ItemUpdate{}); !errors.Is(err, ErrInvalidInput) {
		test.Errorf("empty update: err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.UpdateItem(ctx, 1, db.ItemUpdate{Unit: &empty}); !errors.Is(err, ErrInvalidInput) {
		test.Errorf("blank unit: err = %v, want ErrInvalidInput", err)
	}
	category := "grains"
	if _, err := service.UpdateItem(ctx, 999, db.ItemUpdate{Category: &category}); !errors.Is(err, ErrNotFound) {
		test.Errorf("missing item: err = %v, want ErrNotFound", err)
	}
}

func TestExpiringUsesTheClock(test *testing.T) {
	ctx := context.Background()
	service := newTestService(test)
	_, err := service.Restock(ctx, []db.RestockLine{
		{Name: "Milk", Quantity: 1, ExpirationDate: "2026-12-08"},
		{Name: "Cheese", Quantity: 1, ExpirationDate: "2026-12-09"},
	})
	if err != nil {
		test.Fatalf("Restock failed: %v", err)
	}

	batches, err := service.Expiring(ctx, 3)
	if err != nil {
		test.Fatalf("Expiring failed: %v", err)
	}
	if len(batches) != 1 || batches[0].ItemName != "Milk" {
		test.Errorf("batches = %+v, want only Milk (through 2026-12-08)", batches)
	}

	if _, err := service.Expiring(ctx, -1); !errors.Is(err, ErrInvalidInput) {
		test.Errorf("negative days: err = %v, want ErrInvalidInput", err)
	}
}

func TestListItemsValidation(test *testing.T) {
	service := newTestService(test)
	if _, err := service.ListItems(context.Background(), ListOptions{Sort: "price"}); !errors.Is(err, ErrInvalidInput) {
		test.Errorf("bad sort: err = %v, want ErrInvalidInput", err)
	}
}
