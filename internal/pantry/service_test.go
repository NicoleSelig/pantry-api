package pantry

import (
	"context"
	"errors"
	"testing"
	"github.com/nicoleselig/pantry-api/internal/db"
)

type stubStore struct {
	createFn func(cxt context.Context, item db.PantryItem) (db.PantryItem, error)
	listFn func(ctx context.Context) ([]db.PantryItem, error)
}

func (fakestore *stubStore) CreateItem(ctx context.Context, item db.PantryItem) (db.PantryItem, error) {
	return fakestore.createFn(ctx, item)
}

func (fakestore *stubStore) ListItems(ctx context.Context) ([]db.PantryItem, error) {
	return fakestore.listFn(ctx)
}

func TestServiceCreateItem(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects negative quantity before hitting store", func(t *testing.T){
		called := false
		svc, err := NewService(&stubStore{
			createFn: func(context.Context, db.PantryItem)(db.PantryItem, error) {
			called = true
			return db.PantryItem{}, nil
			},
			listFn: func(context.Context)([]db.PantryItem, error){
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("NewService() failed: %v", err)
		}

		_, err = svc.CreateItem(ctx, db.PantryItem{Name: "Flour", Quantity: -1})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("err = %v, want ErrInvalidInput", err)
		}
		if called {
			t.Fatal("expected store.CreateItem not to be called for invalid input")
		}
	})

	t.Run("maps SQLite unique violationto ErrDuplicateItem", func(t *testing.T){
		svc, err := NewService(&stubStore{
			createFn: func(context.Context, db.PantryItem)(db.PantryItem, error) {
				return db.PantryItem{}, errors.New("SQL Logc error: Unique constraint failed: pantry_item.name")
			},
			listFn: func(context.Context)([]db.PantryItem, error){
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("NewService() failed: %v", err)
		}

		_, err = svc.CreateItem(ctx, db.PantryItem{Name: "Rice", Quantity: 2})
		if !errors.Is(err, ErrDuplicateItem) {
			t.Fatalf("err = %v, want ErrDuplicateItem", err)
		}
	})


	t.Run("trims item name before passing to store", func(t *testing.T){
		var gotName string
		svc, err := NewService(&stubStore{
			createFn: func(_ context.Context, item db.PantryItem)(db.PantryItem, error) {
				gotName = item.Name
				item.ID = 1
				return item, nil
			},
			listFn: func(context.Context)([]db.PantryItem, error){
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("NewService() failed: %v", err)
		}

		created, err := svc.CreateItem(ctx, db.PantryItem{Name: "   Lentils  ", Quantity: 2})
		if err != nil {
			t.Fatalf("CreateItems failed: %v", err)
		}
		if gotName != "Lentils" || created.Name != "Lentils" {
			t.Fatalf("gotName=%q created.Name=%q", gotName, created.Name)
		}

	})
}