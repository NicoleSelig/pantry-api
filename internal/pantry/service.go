package pantry

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nicoleselig/pantry-api/internal/db"
)

var (
	ErrInvalidInput = errors.New("invalid pantry input")
	ErrDuplicateItem = errors.New("pantry item already exists")
)

type Store interface {
	CreateItem(ctx context.Context, item db.PantryItem) (db.PantryItem, error)
	ListItems(ctx context.Context) ([]db.PantryItem, error)
}

type Service struct {
	store Store
}

func NewService(store Store) (*Service, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	return &Service{store: store}, nil
}

func (service *Service) CreateItem(ctx context.Context, item db.PantryItem) (db.PantryItem, error) {
	name := strings.TrimSpace(item.Name)
	if name == "" {
		return db.PantryItem{}, fmt.Errorf("%w: name is required", ErrInvalidInput)
	}
	if item.Quantity < 0 {
		return db.PantryItem{}, fmt.Errorf("%w: quantity cannot be negative", ErrInvalidInput)
	}

	item.Name = name
	created, err := service.store.CreateItem(ctx, item)
	if err != nil {
		if isUniqueViolation(err) {
			return db.PantryItem{}, fmt.Errorf("%w: %q", ErrDuplicateItem, name)
		}
		return db.PantryItem{}, fmt.Errorf("create item in store: %w", err)
	}
	return created, nil
}

func (service *Service) ListItems(ctx context.Context)([]db.PantryItem, error) {
	items, err := service.store.ListItems(ctx)
	if err != nil {
		return nil, fmt.Errorf("list items from store: %w", err)
	}
	return items, nil
}

func isUniqueViolation(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "constraint failed: unique")
}
