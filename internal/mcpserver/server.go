// Package mcpserver exposes the pantry service as MCP tools, shaped around
// what people actually do: shop, cook, throw things out and plan meals.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nicoleselig/pantry-api/internal/db"
	"github.com/nicoleselig/pantry-api/internal/pantry"
)

// instructions are sent to the client when it connects and tell the model how
// this household uses the pantry.
const instructions = `Tracks a household's pantry, fridge and freezer so they can plan meals, waste less and save money.

Quantities live in batches: each purchase is a batch with its own location, expiration date and price. Using or discarding food takes from the soonest-expiring batch first.

Meal planning: this household plans meals around the meat in the freezer. Call list_pantry with location "freezer", plan around the oldest-frozen meat first, then fill in sides from the pantry and fridge. Use expiring_soon to work in anything about to go bad. Meat is tracked in lb, usually in 1 lb portions.

Recording a shopping trip, including from a receipt photo: call list_pantry first and match receipt lines to existing item names (receipts abbreviate, e.g. "GV ORG SPNCH" is Spinach). Skip non-food lines, tax and bag fees. Show the person a draft of the lines (name, quantity, unit, location, price) and let them correct it before calling record_shopping. Receipts have no expiration dates: leave them out and the server estimates from the item's shelf life, or from the freeze date for freezer items. Discounted meat bought to freeze goes in location "freezer".

Prices are in cents (899 means $8.99). Dates are YYYY-MM-DD.`

type tools struct {
	service *pantry.Service
	logger  *slog.Logger
}

// New builds an MCP server with the pantry tools registered.
func New(service *pantry.Service, version string, logger *slog.Logger) *mcp.Server {
	if logger == nil {
		logger = slog.Default()
	}
	handlers := &tools{service: service, logger: logger}

	server := mcp.NewServer(
		&mcp.Implementation{Name: "pantry", Version: version},
		&mcp.ServerOptions{Instructions: instructions},
	)

	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	recordsChange := &mcp.ToolAnnotations{DestructiveHint: boolPointer(false)}

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_pantry",
		Description: "List items with their total quantity, unit, next expiration date and (for frozen food) oldest frozen date, soonest-expiring first. Filter by location to see just the freezer, fridge or pantry.",
		Annotations: readOnly,
	}, handlers.listPantry)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_pantry_item",
		Description: "Show one item with each of its batches (id, quantity, location, frozen date, expiration date, price). Use it to find a batch_id for record_waste or correct_batch.",
		Annotations: readOnly,
	}, handlers.getItem)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_shopping",
		Description: "Record groceries that were bought: one line per product. Each line adds a batch; items that don't exist yet are created. Nothing is saved if any line is invalid.",
		Annotations: recordsChange,
	}, handlers.recordShopping)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_usage",
		Description: "Record food that was eaten or cooked with, e.g. after making a meal. Takes from the soonest-expiring batch first. If more is asked for than is on hand, it uses what there is and reports short_by.",
		Annotations: recordsChange,
	}, handlers.recordUsage)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_waste",
		Description: "Record food that was thrown away, with a reason. This is what the waste report counts, so only use it for waste, not for food that was eaten.",
		Annotations: recordsChange,
	}, handlers.recordWaste)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "expiring_soon",
		Description: "List batches that expire within the next few days, including ones already past their date, soonest first. Estimated dates have expiration_estimated set.",
		Annotations: readOnly,
	}, handlers.expiringSoon)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "waste_report",
		Description: "Total what was thrown away over a period, by item and reason, with the cost where the price is known.",
		Annotations: readOnly,
	}, handlers.wasteReport)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_pantry_item",
		Description: "Change an item's name, unit, category, or the shelf lives used to estimate expiration dates. Does not change quantities.",
		Annotations: recordsChange,
	}, handlers.updateItem)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "correct_batch",
		Description: "Fix a batch's quantity or expiration date when the record doesn't match reality (e.g. there are 9 eggs, not 12). Not for food that was eaten or thrown away: use record_usage or record_waste for those.",
		Annotations: recordsChange,
	}, handlers.correctBatch)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delete_pantry_item",
		Description: "Permanently delete an item and all its batches, e.g. something you'll never buy again. Past waste history is kept.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPointer(true)},
	}, handlers.deleteItem)

	return server
}

func boolPointer(value bool) *bool { return &value }

// --- inputs and outputs ---

type listPantryInput struct {
	Location string `json:"location,omitempty" jsonschema:"only show stock in this location: pantry, fridge or freezer"`
}

type itemsOutput struct {
	Items []db.Item `json:"items"`
}

type itemNameInput struct {
	Name string `json:"name" jsonschema:"the item's name, as list_pantry shows it (case doesn't matter)"`
}

type shoppingLine struct {
	Name            string  `json:"name" jsonschema:"item name; reuse an existing name from list_pantry when it's the same thing"`
	Quantity        float64 `json:"quantity" jsonschema:"amount bought, in the item's unit"`
	Unit            string  `json:"unit,omitempty" jsonschema:"unit, e.g. lb, can, carton, bag. Must match an existing item's unit. Defaults to count for new items"`
	Category        string  `json:"category,omitempty" jsonschema:"category for a new item, e.g. meat, dairy, produce, grains"`
	Location        string  `json:"location,omitempty" jsonschema:"pantry (default), fridge or freezer"`
	PurchasedOn     string  `json:"purchased_on,omitempty" jsonschema:"purchase date YYYY-MM-DD; defaults to today"`
	ExpirationDate  string  `json:"expiration_date,omitempty" jsonschema:"printed expiration date YYYY-MM-DD; leave out to estimate it"`
	FrozenOn        string  `json:"frozen_on,omitempty" jsonschema:"freezer only: date it was frozen; defaults to the purchase date"`
	PriceCents      *int64  `json:"price_cents,omitempty" jsonschema:"total paid for this line, in cents"`
	ShelfLifeDays   *int    `json:"shelf_life_days,omitempty" jsonschema:"typical days this item keeps outside the freezer; saved on the item for future estimates"`
	FreezerLifeDays *int    `json:"freezer_life_days,omitempty" jsonschema:"days this item keeps its quality frozen (e.g. ground meat 120, steaks or chicken 270); saved on the item"`
}

type recordShoppingInput struct {
	Lines []shoppingLine `json:"lines" jsonschema:"one line per product bought"`
}

type batchesOutput struct {
	Batches []db.Batch `json:"batches"`
}

type usageLine struct {
	Name     string  `json:"name" jsonschema:"item name"`
	Quantity float64 `json:"quantity" jsonschema:"amount used, in the item's unit"`
	Location string  `json:"location,omitempty" jsonschema:"only take from this location: pantry, fridge or freezer"`
}

type recordUsageInput struct {
	Lines []usageLine `json:"lines" jsonschema:"one line per item used"`
}

type resultsOutput struct {
	Results []db.UseResult `json:"results"`
}

type wasteLine struct {
	Name     string  `json:"name,omitempty" jsonschema:"item name; needed unless batch_id is given"`
	BatchID  int64   `json:"batch_id,omitempty" jsonschema:"discard from this batch (from get_pantry_item or expiring_soon)"`
	Quantity float64 `json:"quantity,omitempty" jsonschema:"amount thrown away; required with name, defaults to the whole batch with batch_id"`
	Reason   string  `json:"reason" jsonschema:"one of: expired, spoiled, freezer_burn, forgot, other"`
	Note     string  `json:"note,omitempty" jsonschema:"optional detail"`
}

type recordWasteInput struct {
	Lines []wasteLine `json:"lines" jsonschema:"one line per thing thrown away"`
}

type expiringInput struct {
	Days *int `json:"days,omitempty" jsonschema:"how many days ahead to look; defaults to 3"`
}

type wasteReportInput struct {
	From string `json:"from,omitempty" jsonschema:"first day YYYY-MM-DD; defaults to 30 days before to"`
	To   string `json:"to,omitempty" jsonschema:"last day YYYY-MM-DD; defaults to today"`
}

type updateItemInput struct {
	Name            string  `json:"name" jsonschema:"the item's current name"`
	NewName         *string `json:"new_name,omitempty" jsonschema:"rename the item"`
	Unit            *string `json:"unit,omitempty" jsonschema:"change the unit (quantities are not converted)"`
	Category        *string `json:"category,omitempty" jsonschema:"change the category"`
	ShelfLifeDays   *int    `json:"shelf_life_days,omitempty" jsonschema:"days it keeps outside the freezer; 0 clears it"`
	FreezerLifeDays *int    `json:"freezer_life_days,omitempty" jsonschema:"days it keeps its quality frozen; 0 clears it"`
}

type correctBatchInput struct {
	BatchID        int64    `json:"batch_id" jsonschema:"batch to correct, from get_pantry_item"`
	Quantity       *float64 `json:"quantity,omitempty" jsonschema:"the actual amount left; 0 removes the batch"`
	ExpirationDate *string  `json:"expiration_date,omitempty" jsonschema:"the real expiration date YYYY-MM-DD; empty string clears it"`
	Note           string   `json:"note,omitempty" jsonschema:"why it was corrected"`
}

type deleteOutput struct {
	Deleted string `json:"deleted"`
}

// --- handlers ---

func (handlers *tools) listPantry(ctx context.Context, _ *mcp.CallToolRequest, input listPantryInput) (*mcp.CallToolResult, itemsOutput, error) {
	items, err := handlers.service.ListItems(ctx, pantry.ListOptions{Location: input.Location, Sort: "expiration"})
	if err != nil {
		return nil, itemsOutput{}, handlers.toolError(err)
	}
	return nil, itemsOutput{Items: items}, nil
}

func (handlers *tools) getItem(ctx context.Context, _ *mcp.CallToolRequest, input itemNameInput) (*mcp.CallToolResult, db.Item, error) {
	item, err := handlers.service.GetItemByName(ctx, input.Name)
	if err != nil {
		return nil, db.Item{}, handlers.toolError(err)
	}
	return nil, item, nil
}

func (handlers *tools) recordShopping(ctx context.Context, _ *mcp.CallToolRequest, input recordShoppingInput) (*mcp.CallToolResult, batchesOutput, error) {
	lines := make([]db.RestockLine, len(input.Lines))
	for index, line := range input.Lines {
		lines[index] = db.RestockLine{
			Name: line.Name, Quantity: line.Quantity, Unit: line.Unit, Category: line.Category,
			Location: line.Location, PurchasedOn: line.PurchasedOn, ExpirationDate: line.ExpirationDate,
			FrozenOn: line.FrozenOn, PriceCents: line.PriceCents,
			ShelfLifeDays: line.ShelfLifeDays, FreezerLifeDays: line.FreezerLifeDays,
		}
	}
	batches, err := handlers.service.Restock(ctx, lines)
	if err != nil {
		return nil, batchesOutput{}, handlers.toolError(err)
	}
	return nil, batchesOutput{Batches: batches}, nil
}

func (handlers *tools) recordUsage(ctx context.Context, _ *mcp.CallToolRequest, input recordUsageInput) (*mcp.CallToolResult, resultsOutput, error) {
	lines := make([]db.UseLine, len(input.Lines))
	for index, line := range input.Lines {
		lines[index] = db.UseLine{Name: line.Name, Quantity: line.Quantity, Location: line.Location}
	}
	results, err := handlers.service.Consume(ctx, lines)
	if err != nil {
		return nil, resultsOutput{}, handlers.toolError(err)
	}
	return nil, resultsOutput{Results: results}, nil
}

func (handlers *tools) recordWaste(ctx context.Context, _ *mcp.CallToolRequest, input recordWasteInput) (*mcp.CallToolResult, resultsOutput, error) {
	lines := make([]db.DiscardLine, len(input.Lines))
	for index, line := range input.Lines {
		lines[index] = db.DiscardLine{
			Name: line.Name, BatchID: line.BatchID, Quantity: line.Quantity, Reason: line.Reason, Note: line.Note,
		}
	}
	results, err := handlers.service.Discard(ctx, lines)
	if err != nil {
		return nil, resultsOutput{}, handlers.toolError(err)
	}
	return nil, resultsOutput{Results: results}, nil
}

func (handlers *tools) expiringSoon(ctx context.Context, _ *mcp.CallToolRequest, input expiringInput) (*mcp.CallToolResult, batchesOutput, error) {
	days := pantry.DefaultExpiringDays
	if input.Days != nil {
		days = *input.Days
	}
	batches, err := handlers.service.Expiring(ctx, days)
	if err != nil {
		return nil, batchesOutput{}, handlers.toolError(err)
	}
	return nil, batchesOutput{Batches: batches}, nil
}

func (handlers *tools) wasteReport(ctx context.Context, _ *mcp.CallToolRequest, input wasteReportInput) (*mcp.CallToolResult, db.WasteReport, error) {
	report, err := handlers.service.WasteReport(ctx, input.From, input.To)
	if err != nil {
		return nil, db.WasteReport{}, handlers.toolError(err)
	}
	return nil, report, nil
}

func (handlers *tools) updateItem(ctx context.Context, _ *mcp.CallToolRequest, input updateItemInput) (*mcp.CallToolResult, db.Item, error) {
	item, err := handlers.service.GetItemByName(ctx, input.Name)
	if err != nil {
		return nil, db.Item{}, handlers.toolError(err)
	}
	updated, err := handlers.service.UpdateItem(ctx, item.ID, db.ItemUpdate{
		Name: input.NewName, Unit: input.Unit, Category: input.Category,
		ShelfLifeDays: input.ShelfLifeDays, FreezerLifeDays: input.FreezerLifeDays,
	})
	if err != nil {
		return nil, db.Item{}, handlers.toolError(err)
	}
	return nil, updated, nil
}

func (handlers *tools) correctBatch(ctx context.Context, _ *mcp.CallToolRequest, input correctBatchInput) (*mcp.CallToolResult, db.Batch, error) {
	batch, err := handlers.service.UpdateBatch(ctx, input.BatchID, db.BatchUpdate{
		Quantity: input.Quantity, ExpirationDate: input.ExpirationDate, Note: input.Note,
	})
	if err != nil {
		return nil, db.Batch{}, handlers.toolError(err)
	}
	return nil, batch, nil
}

func (handlers *tools) deleteItem(ctx context.Context, _ *mcp.CallToolRequest, input itemNameInput) (*mcp.CallToolResult, deleteOutput, error) {
	item, err := handlers.service.GetItemByName(ctx, input.Name)
	if err != nil {
		return nil, deleteOutput{}, handlers.toolError(err)
	}
	if err := handlers.service.DeleteItem(ctx, item.ID); err != nil {
		return nil, deleteOutput{}, handlers.toolError(err)
	}
	return nil, deleteOutput{Deleted: item.Name}, nil
}

// toolError turns a service error into a message for the model. The SDK
// reports a returned error as a tool result with isError set, so the model
// can see it and react. Unknown errors are logged and reported generically.
func (handlers *tools) toolError(err error) error {
	if errors.Is(err, pantry.ErrInvalidInput) || errors.Is(err, pantry.ErrDuplicateItem) || errors.Is(err, pantry.ErrNotFound) {
		return err
	}
	handlers.logger.Error("pantry service error", "error", err)
	return fmt.Errorf("internal error")
}
