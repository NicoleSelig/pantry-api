// Package httpapi exposes the pantry service as a JSON HTTP API.
//
//	GET    /items?location=&sort=   list items with totals (sort: name | expiration)
//	GET    /items/{id}              one item with its batches
//	PATCH  /items/{id}              change name, unit, category or shelf lives
//	DELETE /items/{id}              delete an item and its batches
//	PATCH  /batches/{id}            correct a batch's quantity or expiration date
//	POST   /restock                 {"lines": [...]} record a shopping trip
//	POST   /consume                 {"lines": [...]} record food that was used
//	POST   /discard                 {"lines": [...]} record food that was thrown away
//	GET    /expiring?days=3         batches expiring soon (or already expired)
//	GET    /reports/waste?from=&to= what was thrown away, and what it cost
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/nicoleselig/pantry-api/internal/db"
	"github.com/nicoleselig/pantry-api/internal/pantry"
)

// maxBodyBytes caps the size of a request body.
const maxBodyBytes = 1 << 20 // 1 MiB

type errorResponse struct {
	Error string `json:"error"`
}

// linesRequest is the body of POST /restock, /consume and /discard.
type linesRequest[Line any] struct {
	Lines []Line `json:"lines"`
}

type handler struct {
	service *pantry.Service
	logger  *slog.Logger
}

// Register adds the pantry routes to mux.
func Register(mux *http.ServeMux, service *pantry.Service, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	api := &handler{service: service, logger: logger}
	mux.HandleFunc("GET /items", api.listItems)
	mux.HandleFunc("GET /items/{id}", api.getItem)
	mux.HandleFunc("PATCH /items/{id}", api.updateItem)
	mux.HandleFunc("DELETE /items/{id}", api.deleteItem)
	mux.HandleFunc("PATCH /batches/{id}", api.updateBatch)
	mux.HandleFunc("POST /restock", api.restock)
	mux.HandleFunc("POST /consume", api.consume)
	mux.HandleFunc("POST /discard", api.discard)
	mux.HandleFunc("GET /expiring", api.expiring)
	mux.HandleFunc("GET /reports/waste", api.wasteReport)
}

func (api *handler) listItems(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	items, err := api.service.ListItems(request.Context(), pantry.ListOptions{
		Location: query.Get("location"),
		Sort:     query.Get("sort"),
	})
	api.respond(writer, http.StatusOK, items, err)
}

func (api *handler) getItem(writer http.ResponseWriter, request *http.Request) {
	id, ok := pathID(writer, request)
	if !ok {
		return
	}
	item, err := api.service.GetItem(request.Context(), id)
	api.respond(writer, http.StatusOK, item, err)
}

func (api *handler) updateItem(writer http.ResponseWriter, request *http.Request) {
	id, ok := pathID(writer, request)
	if !ok {
		return
	}
	var update db.ItemUpdate
	if !decodeJSON(writer, request, &update) {
		return
	}
	item, err := api.service.UpdateItem(request.Context(), id, update)
	api.respond(writer, http.StatusOK, item, err)
}

func (api *handler) deleteItem(writer http.ResponseWriter, request *http.Request) {
	id, ok := pathID(writer, request)
	if !ok {
		return
	}
	if err := api.service.DeleteItem(request.Context(), id); err != nil {
		api.writeServiceError(writer, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (api *handler) updateBatch(writer http.ResponseWriter, request *http.Request) {
	id, ok := pathID(writer, request)
	if !ok {
		return
	}
	var update db.BatchUpdate
	if !decodeJSON(writer, request, &update) {
		return
	}
	batch, err := api.service.UpdateBatch(request.Context(), id, update)
	api.respond(writer, http.StatusOK, batch, err)
}

func (api *handler) restock(writer http.ResponseWriter, request *http.Request) {
	var body linesRequest[db.RestockLine]
	if !decodeJSON(writer, request, &body) {
		return
	}
	batches, err := api.service.Restock(request.Context(), body.Lines)
	api.respond(writer, http.StatusCreated, batches, err)
}

func (api *handler) consume(writer http.ResponseWriter, request *http.Request) {
	var body linesRequest[db.UseLine]
	if !decodeJSON(writer, request, &body) {
		return
	}
	results, err := api.service.Consume(request.Context(), body.Lines)
	api.respond(writer, http.StatusOK, results, err)
}

func (api *handler) discard(writer http.ResponseWriter, request *http.Request) {
	var body linesRequest[db.DiscardLine]
	if !decodeJSON(writer, request, &body) {
		return
	}
	results, err := api.service.Discard(request.Context(), body.Lines)
	api.respond(writer, http.StatusOK, results, err)
}

func (api *handler) expiring(writer http.ResponseWriter, request *http.Request) {
	days := pantry.DefaultExpiringDays
	if raw := request.URL.Query().Get("days"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeJSON(writer, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("days must be a whole number, got %q", raw)})
			return
		}
		days = parsed
	}
	batches, err := api.service.Expiring(request.Context(), days)
	api.respond(writer, http.StatusOK, batches, err)
}

func (api *handler) wasteReport(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	report, err := api.service.WasteReport(request.Context(), query.Get("from"), query.Get("to"))
	api.respond(writer, http.StatusOK, report, err)
}

// respond writes value with the given status, or the error if there is one.
func (api *handler) respond(writer http.ResponseWriter, status int, value any, err error) {
	if err != nil {
		api.writeServiceError(writer, err)
		return
	}
	writeJSON(writer, status, value)
}

// writeServiceError maps service errors to HTTP status codes. Unknown errors
// are logged and reported generically so internal details don't leak.
func (api *handler) writeServiceError(writer http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pantry.ErrInvalidInput):
		writeJSON(writer, http.StatusBadRequest, errorResponse{Error: err.Error()})
	case errors.Is(err, pantry.ErrNotFound):
		writeJSON(writer, http.StatusNotFound, errorResponse{Error: err.Error()})
	case errors.Is(err, pantry.ErrDuplicateItem):
		writeJSON(writer, http.StatusConflict, errorResponse{Error: err.Error()})
	default:
		api.logger.Error("pantry service error", "error", err)
		writeJSON(writer, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
	}
}

// pathID reads the {id} path value. On failure it writes a 400 and returns false.
func pathID(writer http.ResponseWriter, request *http.Request) (int64, bool) {
	raw := request.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		writeJSON(writer, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("invalid id %q", raw)})
		return 0, false
	}
	return id, true
}

// decodeJSON reads the request body into target, rejecting unknown fields so
// typos like "quantitiy" are caught. On failure it writes a 400 and returns false.
func decodeJSON(writer http.ResponseWriter, request *http.Request, target any) bool {
	request.Body = http.MaxBytesReader(writer, request.Body, maxBodyBytes)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSON(writer, http.StatusBadRequest, errorResponse{Error: "invalid JSON body: " + err.Error()})
		return false
	}
	return true
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
