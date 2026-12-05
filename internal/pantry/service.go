// Package pantry validates requests and applies the pantry's rules before
// anything reaches the database.
package pantry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nicoleselig/pantry-api/internal/db"
)

var (
	ErrInvalidInput = errors.New("invalid pantry input")
	// These come from the store, so callers can check for them without
	// importing db.
	ErrDuplicateItem = db.ErrDuplicateItem
	ErrNotFound      = db.ErrNotFound
)

// Locations a batch can be kept in.
var Locations = []string{db.LocationPantry, db.LocationFridge, db.LocationFreezer}

// DiscardReasons are the allowed reasons for throwing food away.
var DiscardReasons = []string{"expired", "spoiled", "freezer_burn", "forgot", "other"}

const (
	maxLinesPerRequest = 100
	maxNameLength      = 100
	maxShelfLifeDays   = 3650

	// DefaultExpiringDays is how far ahead Expiring looks when not told.
	DefaultExpiringDays = 3
	// DefaultWasteReportDays is the waste report's period when no dates are given.
	DefaultWasteReportDays = 30
)

type Store interface {
	ListItems(ctx context.Context, filter db.ItemFilter) ([]db.Item, error)
	GetItem(ctx context.Context, id int64) (db.Item, error)
	GetItemByName(ctx context.Context, name string) (db.Item, error)
	UpdateItem(ctx context.Context, id int64, update db.ItemUpdate, now time.Time) (db.Item, error)
	DeleteItem(ctx context.Context, id int64) error
	Restock(ctx context.Context, lines []db.RestockLine, now time.Time) ([]db.Batch, error)
	Consume(ctx context.Context, lines []db.UseLine, now time.Time) ([]db.UseResult, error)
	Discard(ctx context.Context, lines []db.DiscardLine, now time.Time) ([]db.UseResult, error)
	UpdateBatch(ctx context.Context, id int64, update db.BatchUpdate, now time.Time) (db.Batch, error)
	ExpiringBatches(ctx context.Context, through string) ([]db.Batch, error)
	WasteReport(ctx context.Context, from, to string) (db.WasteReport, error)
}

type Service struct {
	store Store
	// now is the clock; tests replace it to get predictable dates.
	now func() time.Time
}

func NewService(store Store) (*Service, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	return &Service{store: store, now: time.Now}, nil
}

// ListOptions narrows ListItems.
type ListOptions struct {
	// Location is "", "pantry", "fridge" or "freezer".
	Location string
	// Sort is "name" (the default) or "expiration".
	Sort string
}

func (service *Service) ListItems(ctx context.Context, options ListOptions) ([]db.Item, error) {
	location, err := cleanLocation(options.Location)
	if err != nil {
		return nil, err
	}
	sortBy := strings.ToLower(strings.TrimSpace(options.Sort))
	if sortBy != "" && sortBy != "name" && sortBy != "expiration" {
		return nil, invalid("sort must be \"name\" or \"expiration\", got %q", options.Sort)
	}

	items, err := service.store.ListItems(ctx, db.ItemFilter{Location: location, SortByExpiration: sortBy == "expiration"})
	return items, storeError("list items", err)
}

func (service *Service) GetItem(ctx context.Context, id int64) (db.Item, error) {
	item, err := service.store.GetItem(ctx, id)
	return item, storeError("get item", err)
}

func (service *Service) GetItemByName(ctx context.Context, name string) (db.Item, error) {
	name, err := cleanName(name)
	if err != nil {
		return db.Item{}, err
	}
	item, err := service.store.GetItemByName(ctx, name)
	return item, storeError("get item", err)
}

func (service *Service) UpdateItem(ctx context.Context, id int64, update db.ItemUpdate) (db.Item, error) {
	if update.Name == nil && update.Unit == nil && update.Category == nil &&
		update.ShelfLifeDays == nil && update.FreezerLifeDays == nil {
		return db.Item{}, invalid("nothing to update")
	}
	if update.Name != nil {
		name, err := cleanName(*update.Name)
		if err != nil {
			return db.Item{}, err
		}
		update.Name = &name
	}
	var err error
	if update.Unit, err = cleanOptionalText("unit", update.Unit); err != nil {
		return db.Item{}, err
	}
	if update.Category, err = cleanOptionalText("category", update.Category); err != nil {
		return db.Item{}, err
	}
	if err := checkDays("shelf_life_days", update.ShelfLifeDays, true); err != nil {
		return db.Item{}, err
	}
	if err := checkDays("freezer_life_days", update.FreezerLifeDays, true); err != nil {
		return db.Item{}, err
	}

	item, err := service.store.UpdateItem(ctx, id, update, service.now())
	return item, storeError("update item", err)
}

func (service *Service) DeleteItem(ctx context.Context, id int64) error {
	return storeError("delete item", service.store.DeleteItem(ctx, id))
}

// Restock records a shopping trip: one new batch per line. Unknown items are
// created. Nothing is saved unless every line is valid.
func (service *Service) Restock(ctx context.Context, lines []db.RestockLine) ([]db.Batch, error) {
	if err := checkLineCount(len(lines)); err != nil {
		return nil, err
	}
	cleaned := make([]db.RestockLine, len(lines))
	for index, line := range lines {
		line, err := cleanRestockLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", index+1, err)
		}
		cleaned[index] = line
	}

	batches, err := service.store.Restock(ctx, cleaned, service.now())
	return batches, storeError("restock", err)
}

func cleanRestockLine(line db.RestockLine) (db.RestockLine, error) {
	var err error
	if line.Name, err = cleanName(line.Name); err != nil {
		return line, err
	}
	if err := checkPositive("quantity", line.Quantity); err != nil {
		return line, err
	}
	line.Unit = strings.TrimSpace(line.Unit)
	line.Category = strings.TrimSpace(line.Category)
	if line.Location, err = cleanLocation(line.Location); err != nil {
		return line, err
	}
	if line.Location == "" {
		line.Location = db.LocationPantry
	}
	if line.PurchasedOn, err = cleanDate("purchased_on", line.PurchasedOn); err != nil {
		return line, err
	}
	if line.ExpirationDate, err = cleanDate("expiration_date", line.ExpirationDate); err != nil {
		return line, err
	}
	if line.FrozenOn, err = cleanDate("frozen_on", line.FrozenOn); err != nil {
		return line, err
	}
	if line.FrozenOn != "" && line.Location != db.LocationFreezer {
		return line, invalid("frozen_on only applies to the freezer, but location is %q", line.Location)
	}
	if line.PriceCents != nil && *line.PriceCents < 0 {
		return line, invalid("price_cents cannot be negative")
	}
	if err := checkDays("shelf_life_days", line.ShelfLifeDays, false); err != nil {
		return line, err
	}
	if err := checkDays("freezer_life_days", line.FreezerLifeDays, false); err != nil {
		return line, err
	}
	return line, nil
}

// Consume records food that was used, soonest-expiring first. Asking for more
// than is on hand uses what there is; the result's short_by says how much was missing.
func (service *Service) Consume(ctx context.Context, lines []db.UseLine) ([]db.UseResult, error) {
	if err := checkLineCount(len(lines)); err != nil {
		return nil, err
	}
	cleaned := make([]db.UseLine, len(lines))
	for index, line := range lines {
		var err error
		if line.Name, err = cleanName(line.Name); err == nil {
			err = checkPositive("quantity", line.Quantity)
		}
		if err == nil {
			line.Location, err = cleanLocation(line.Location)
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", index+1, err)
		}
		cleaned[index] = line
	}

	results, err := service.store.Consume(ctx, cleaned, service.now())
	return results, storeError("consume", err)
}

// Discard records food that was thrown away, with a reason from DiscardReasons.
func (service *Service) Discard(ctx context.Context, lines []db.DiscardLine) ([]db.UseResult, error) {
	if err := checkLineCount(len(lines)); err != nil {
		return nil, err
	}
	cleaned := make([]db.DiscardLine, len(lines))
	for index, line := range lines {
		line, err := cleanDiscardLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", index+1, err)
		}
		cleaned[index] = line
	}

	results, err := service.store.Discard(ctx, cleaned, service.now())
	return results, storeError("discard", err)
}

func cleanDiscardLine(line db.DiscardLine) (db.DiscardLine, error) {
	line.Name = strings.TrimSpace(line.Name)
	switch {
	case line.BatchID < 0:
		return line, invalid("batch_id must be positive")
	case line.BatchID == 0 && line.Name == "":
		return line, invalid("give a name or a batch_id")
	case line.BatchID == 0:
		if err := checkPositive("quantity", line.Quantity); err != nil {
			return line, err
		}
	case line.Quantity < 0 || math.IsNaN(line.Quantity):
		return line, invalid("quantity cannot be negative")
	}

	var err error
	if line.Location, err = cleanLocation(line.Location); err != nil {
		return line, err
	}
	line.Reason = strings.ToLower(strings.TrimSpace(line.Reason))
	if line.Reason == "" {
		line.Reason = "other"
	}
	if !slices.Contains(DiscardReasons, line.Reason) {
		return line, invalid("reason must be one of %s, got %q", strings.Join(DiscardReasons, ", "), line.Reason)
	}
	line.Note = strings.TrimSpace(line.Note)
	return line, nil
}

// UpdateBatch corrects a batch's quantity or expiration date.
func (service *Service) UpdateBatch(ctx context.Context, id int64, update db.BatchUpdate) (db.Batch, error) {
	if update.Quantity == nil && update.ExpirationDate == nil {
		return db.Batch{}, invalid("nothing to update")
	}
	if update.Quantity != nil && (*update.Quantity < 0 || math.IsNaN(*update.Quantity) || math.IsInf(*update.Quantity, 0)) {
		return db.Batch{}, invalid("quantity cannot be negative")
	}
	if update.ExpirationDate != nil {
		date, err := cleanDate("expiration_date", *update.ExpirationDate)
		if err != nil {
			return db.Batch{}, err
		}
		update.ExpirationDate = &date
	}
	update.Note = strings.TrimSpace(update.Note)

	batch, err := service.store.UpdateBatch(ctx, id, update, service.now())
	return batch, storeError("update batch", err)
}

// Expiring lists batches that expire within the given number of days,
// including ones already expired.
func (service *Service) Expiring(ctx context.Context, withinDays int) ([]db.Batch, error) {
	if withinDays < 0 || withinDays > 365 {
		return nil, invalid("days must be between 0 and 365, got %d", withinDays)
	}
	through := service.now().AddDate(0, 0, withinDays).Format(db.DateLayout)
	batches, err := service.store.ExpiringBatches(ctx, through)
	return batches, storeError("expiring batches", err)
}

// WasteReport totals what was thrown away between two dates (inclusive).
// Empty dates default to the last DefaultWasteReportDays days.
func (service *Service) WasteReport(ctx context.Context, from, to string) (db.WasteReport, error) {
	var err error
	if from, err = cleanDate("from", from); err != nil {
		return db.WasteReport{}, err
	}
	if to, err = cleanDate("to", to); err != nil {
		return db.WasteReport{}, err
	}
	if to == "" {
		to = service.now().Format(db.DateLayout)
	}
	if from == "" {
		if from, err = db.AddDays(to, -DefaultWasteReportDays); err != nil {
			return db.WasteReport{}, err
		}
	}
	if from > to {
		return db.WasteReport{}, invalid("from (%s) is after to (%s)", from, to)
	}

	report, err := service.store.WasteReport(ctx, from, to)
	return report, storeError("waste report", err)
}

// storeError passes through errors callers can act on and adds context to the rest.
func storeError(action string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, db.ErrUnitMismatch):
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrDuplicateItem):
		return err
	default:
		return fmt.Errorf("%s: %w", action, err)
	}
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
}

func checkLineCount(count int) error {
	if count == 0 {
		return invalid("at least one line is required")
	}
	if count > maxLinesPerRequest {
		return invalid("at most %d lines per request, got %d", maxLinesPerRequest, count)
	}
	return nil
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid("name is required")
	}
	if len(name) > maxNameLength {
		return "", invalid("name is longer than %d characters", maxNameLength)
	}
	return name, nil
}

// cleanOptionalText trims a field that was given (non-nil) and rejects it if empty.
func cleanOptionalText(field string, value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil, invalid("%s cannot be empty", field)
	}
	return &trimmed, nil
}

func checkPositive(field string, value float64) error {
	if !(value > 0) || math.IsInf(value, 0) { // !(value > 0) also catches NaN
		return invalid("%s must be greater than 0", field)
	}
	return nil
}

func cleanLocation(location string) (string, error) {
	location = strings.ToLower(strings.TrimSpace(location))
	if location != "" && !slices.Contains(Locations, location) {
		return "", invalid("location must be one of %s, got %q", strings.Join(Locations, ", "), location)
	}
	return location, nil
}

func cleanDate(field, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if _, err := time.Parse(db.DateLayout, value); err != nil {
		return "", invalid("%s must be a date like 2026-12-31, got %q", field, value)
	}
	return value, nil
}

// checkDays validates a shelf life. allowZero permits 0, which means "clear it".
func checkDays(field string, days *int, allowZero bool) error {
	if days == nil {
		return nil
	}
	low := 1
	if allowZero {
		low = 0
	}
	if *days < low || *days > maxShelfLifeDays {
		return invalid("%s must be between %d and %d", field, low, maxShelfLifeDays)
	}
	return nil
}
