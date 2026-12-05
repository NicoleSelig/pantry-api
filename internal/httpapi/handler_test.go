package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nicoleselig/pantry-api/internal/db"
	"github.com/nicoleselig/pantry-api/internal/pantry"
)

// testAPI runs requests through the real routes, service and a temp SQLite store.
type testAPI struct {
	test  *testing.T
	mux   *http.ServeMux
	store *db.Store
}

func newTestAPI(test *testing.T) *testAPI {
	test.Helper()
	store, err := db.Open(context.Background(), filepath.Join(test.TempDir(), "pantry.db"))
	if err != nil {
		test.Fatalf("db.Open failed: %v", err)
	}
	test.Cleanup(func() { store.Close() })

	service, err := pantry.NewService(store)
	if err != nil {
		test.Fatalf("NewService failed: %v", err)
	}
	mux := http.NewServeMux()
	Register(mux, service, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &testAPI{test: test, mux: mux, store: store}
}

// call sends a request and checks the status. If target is non-nil the
// response body is decoded into it.
func (api *testAPI) call(method, path, body string, wantStatus int, target any) string {
	api.test.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	recorder := httptest.NewRecorder()
	api.mux.ServeHTTP(recorder, httptest.NewRequest(method, path, reader))

	if recorder.Code != wantStatus {
		api.test.Fatalf("%s %s: status = %d, want %d; body = %s", method, path, recorder.Code, wantStatus, recorder.Body.String())
	}
	if target != nil {
		if err := json.Unmarshal(recorder.Body.Bytes(), target); err != nil {
			api.test.Fatalf("%s %s: decode body: %v", method, path, err)
		}
	}
	return recorder.Body.String()
}

func TestShoppingCookingAndWaste(test *testing.T) {
	api := newTestAPI(test)

	var batches []db.Batch
	api.call("POST", "/restock", `{"lines": [
		{"name": "Ground beef", "quantity": 3, "unit": "lb", "location": "freezer", "price_cents": 897},
		{"name": "Milk", "quantity": 1, "unit": "carton", "location": "fridge", "expiration_date": "2026-01-01"}
	]}`, http.StatusCreated, &batches)
	if len(batches) != 2 || batches[0].FrozenOn == "" || !batches[0].ExpirationEstimated {
		test.Fatalf("batches = %+v", batches)
	}

	var items []db.Item
	api.call("GET", "/items?location=freezer", "", http.StatusOK, &items)
	if len(items) != 1 || items[0].Name != "Ground beef" || items[0].TotalQuantity != 3 {
		test.Fatalf("freezer items = %+v", items)
	}

	var results []db.UseResult
	api.call("POST", "/consume", `{"lines": [{"name": "ground beef", "quantity": 1}]}`, http.StatusOK, &results)
	if results[0].Remaining != 2 {
		test.Errorf("remaining = %v, want 2", results[0].Remaining)
	}

	api.call("POST", "/discard", `{"lines": [{"name": "Milk", "quantity": 1, "reason": "expired"}]}`, http.StatusOK, &results)

	var expiring []db.Batch
	api.call("GET", "/expiring?days=7", "", http.StatusOK, &expiring)
	if len(expiring) != 0 {
		test.Errorf("expiring = %+v, want none (milk was discarded)", expiring)
	}

	var report db.WasteReport
	api.call("GET", "/reports/waste", "", http.StatusOK, &report)
	// Discarded today, so it falls in the default 30-day period.
	if len(report.Lines) != 1 || report.Lines[0].ItemName != "Milk" {
		test.Errorf("report = %+v", report)
	}
}

func TestItemAndBatchEndpoints(test *testing.T) {
	api := newTestAPI(test)
	var batches []db.Batch
	api.call("POST", "/restock", `{"lines": [{"name": "Eggs", "quantity": 12}]}`, http.StatusCreated, &batches)
	itemPath := "/items/" + strconv.FormatInt(batches[0].ItemID, 10)

	var item db.Item
	api.call("PATCH", itemPath, `{"category": "dairy", "shelf_life_days": 21}`, http.StatusOK, &item)
	if item.Category != "dairy" || item.ShelfLifeDays == nil || *item.ShelfLifeDays != 21 {
		test.Errorf("item = %+v", item)
	}

	var batch db.Batch
	api.call("PATCH", "/batches/"+strconv.FormatInt(batches[0].ID, 10), `{"quantity": 10}`, http.StatusOK, &batch)
	if batch.Quantity != 10 {
		test.Errorf("batch quantity = %v, want 10", batch.Quantity)
	}

	api.call("GET", itemPath, "", http.StatusOK, &item)
	if len(item.Batches) != 1 || item.TotalQuantity != 10 {
		test.Errorf("item = %+v, want one batch of 10", item)
	}

	api.call("DELETE", itemPath, "", http.StatusNoContent, nil)
	api.call("GET", itemPath, "", http.StatusNotFound, nil)
}

func TestEmptyListsEncodeAsArrays(test *testing.T) {
	api := newTestAPI(test)
	for _, path := range []string{"/items", "/expiring"} {
		if body := strings.TrimSpace(api.call("GET", path, "", http.StatusOK, nil)); body != "[]" {
			test.Errorf("GET %s = %q, want []", path, body)
		}
	}
}

func TestErrorStatuses(test *testing.T) {
	api := newTestAPI(test)
	api.call("POST", "/restock", `{"lines": [{"name": "Rice", "quantity": 1, "unit": "kg"}, {"name": "Beans", "quantity": 1}]}`, http.StatusCreated, nil)

	tests := []struct {
		name, method, path, body string
		wantStatus               int
	}{
		{"malformed JSON", "POST", "/restock", `{"lines": [`, http.StatusBadRequest},
		{"unknown field", "POST", "/restock", `{"lines": [{"name": "Rice", "quantitiy": 1}]}`, http.StatusBadRequest},
		{"validation error", "POST", "/restock", `{"lines": [{"name": "Rice", "quantity": -1}]}`, http.StatusBadRequest},
		{"unit mismatch", "POST", "/restock", `{"lines": [{"name": "Rice", "quantity": 1, "unit": "g"}]}`, http.StatusBadRequest},
		{"consume unknown item", "POST", "/consume", `{"lines": [{"name": "Saffron", "quantity": 1}]}`, http.StatusNotFound},
		{"bad reason", "POST", "/discard", `{"lines": [{"name": "Rice", "quantity": 1, "reason": "meh"}]}`, http.StatusBadRequest},
		{"bad id", "GET", "/items/abc", "", http.StatusBadRequest},
		{"missing item", "GET", "/items/999", "", http.StatusNotFound},
		{"rename to existing", "PATCH", "/items/1", `{"name": "beans"}`, http.StatusConflict},
		{"missing batch", "PATCH", "/batches/999", `{"quantity": 1}`, http.StatusNotFound},
		{"bad days", "GET", "/expiring?days=soon", "", http.StatusBadRequest},
		{"bad report dates", "GET", "/reports/waste?from=2026-12-31&to=2026-12-01", "", http.StatusBadRequest},
	}
	for _, testCase := range tests {
		test.Run(testCase.name, func(test *testing.T) {
			api.test = test
			api.call(testCase.method, testCase.path, testCase.body, testCase.wantStatus, nil)
		})
	}
}

func TestInternalErrorsAreHidden(test *testing.T) {
	api := newTestAPI(test)
	api.store.Close() // every query now fails with "sql: database is closed"

	body := api.call("GET", "/items", "", http.StatusInternalServerError, nil)
	if strings.Contains(body, "closed") {
		test.Errorf("body leaked internal error: %s", body)
	}
}
