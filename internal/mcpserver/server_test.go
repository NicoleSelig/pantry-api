package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nicoleselig/pantry-api/internal/db"
	"github.com/nicoleselig/pantry-api/internal/pantry"
)

type testClient struct {
	test    *testing.T
	session *mcp.ClientSession
	store   *db.Store
}

// connect starts the server on a real service and temp store, and connects
// an MCP client to it over an in-memory transport.
func connect(test *testing.T) *testClient {
	test.Helper()
	ctx := context.Background()

	store, err := db.Open(ctx, filepath.Join(test.TempDir(), "pantry.db"))
	if err != nil {
		test.Fatalf("db.Open failed: %v", err)
	}
	test.Cleanup(func() { store.Close() })
	service, err := pantry.NewService(store)
	if err != nil {
		test.Fatalf("NewService failed: %v", err)
	}

	server := New(service, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		test.Fatalf("server.Connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		test.Fatalf("client.Connect: %v", err)
	}
	test.Cleanup(func() { session.Close() })
	return &testClient{test: test, session: session, store: store}
}

// call runs a tool that should succeed and decodes its structured output.
func (client *testClient) call(tool string, arguments map[string]any, output any) {
	client.test.Helper()
	result := client.callRaw(tool, arguments)
	if result.IsError {
		client.test.Fatalf("%s returned error: %s", tool, resultText(result))
	}
	if output == nil {
		return
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		client.test.Fatalf("%s: marshal structured content: %v", tool, err)
	}
	if err := json.Unmarshal(raw, output); err != nil {
		client.test.Fatalf("%s: decode structured content: %v", tool, err)
	}
}

// callError runs a tool that should fail and returns its error text.
func (client *testClient) callError(tool string, arguments map[string]any) string {
	client.test.Helper()
	result := client.callRaw(tool, arguments)
	if !result.IsError {
		client.test.Fatalf("%s: expected an error result", tool)
	}
	return resultText(result)
}

func (client *testClient) callRaw(tool string, arguments map[string]any) *mcp.CallToolResult {
	client.test.Helper()
	result, err := client.session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
	if err != nil {
		client.test.Fatalf("CallTool(%s): %v", tool, err)
	}
	return result
}

func resultText(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestToolsAreRegisteredWithInstructions(test *testing.T) {
	client := connect(test)

	if !strings.Contains(client.session.InitializeResult().Instructions, "freezer") {
		test.Error("server instructions should explain freezer meal planning")
	}

	result, err := client.session.ListTools(context.Background(), nil)
	if err != nil {
		test.Fatalf("ListTools: %v", err)
	}
	registered := map[string]bool{}
	for _, tool := range result.Tools {
		registered[tool.Name] = true
	}
	for _, want := range []string{
		"list_pantry", "get_pantry_item", "record_shopping", "record_usage", "record_waste",
		"expiring_soon", "waste_report", "update_pantry_item", "correct_batch", "delete_pantry_item",
	} {
		if !registered[want] {
			test.Errorf("tool %q not registered", want)
		}
	}
}

func TestFreezerMealFlow(test *testing.T) {
	client := connect(test)

	var shopping batchesOutput
	client.call("record_shopping", map[string]any{"lines": []any{
		map[string]any{"name": "Ground beef", "quantity": 3, "unit": "lb", "location": "freezer", "price_cents": 897, "freezer_life_days": 120},
		map[string]any{"name": "Chicken thighs", "quantity": 2, "unit": "lb", "location": "freezer", "frozen_on": "2026-09-01"},
		map[string]any{"name": "Rice", "quantity": 2, "unit": "kg"},
	}}, &shopping)
	if len(shopping.Batches) != 3 {
		test.Fatalf("batches = %+v", shopping.Batches)
	}

	var freezer itemsOutput
	client.call("list_pantry", map[string]any{"location": "freezer"}, &freezer)
	if len(freezer.Items) != 2 || freezer.Items[0].Name != "Chicken thighs" {
		test.Fatalf("freezer = %+v, want the older chicken first", freezer.Items)
	}

	var usage resultsOutput
	client.call("record_usage", map[string]any{"lines": []any{
		map[string]any{"name": "chicken thighs", "quantity": 1},
		map[string]any{"name": "Rice", "quantity": 0.5},
	}}, &usage)
	if usage.Results[0].Remaining != 1 || usage.Results[1].Remaining != 1.5 {
		test.Errorf("results = %+v", usage.Results)
	}

	var waste resultsOutput
	client.call("record_waste", map[string]any{"lines": []any{
		map[string]any{"name": "Ground beef", "quantity": 1, "reason": "freezer_burn"},
	}}, &waste)
	if waste.Results[0].CostCents == nil || *waste.Results[0].CostCents != 299 {
		test.Errorf("waste cost = %v, want 299", waste.Results[0].CostCents)
	}

	var report db.WasteReport
	client.call("waste_report", map[string]any{}, &report)
	if report.TotalCostCents != 299 {
		test.Errorf("report total = %d, want 299", report.TotalCostCents)
	}
}

func TestItemAndBatchTools(test *testing.T) {
	client := connect(test)
	client.call("record_shopping", map[string]any{"lines": []any{
		map[string]any{"name": "Eggs", "quantity": 12, "location": "fridge", "expiration_date": "2000-01-01"},
	}}, nil)

	var expiring batchesOutput
	client.call("expiring_soon", map[string]any{}, &expiring)
	if len(expiring.Batches) != 1 {
		test.Fatalf("expiring = %+v, want the long-expired eggs", expiring.Batches)
	}

	var corrected db.Batch
	client.call("correct_batch", map[string]any{"batch_id": expiring.Batches[0].ID, "quantity": 9, "expiration_date": "2099-01-01"}, &corrected)
	if corrected.Quantity != 9 || corrected.ExpirationDate != "2099-01-01" {
		test.Errorf("corrected = %+v", corrected)
	}

	var renamed db.Item
	client.call("update_pantry_item", map[string]any{"name": "eggs", "new_name": "Free-range eggs", "shelf_life_days": 28}, &renamed)
	if renamed.Name != "Free-range eggs" || renamed.TotalQuantity != 9 {
		test.Errorf("renamed = %+v", renamed)
	}

	var item db.Item
	client.call("get_pantry_item", map[string]any{"name": "free-range EGGS"}, &item)
	if len(item.Batches) != 1 {
		test.Errorf("item batches = %+v", item.Batches)
	}

	var deleted deleteOutput
	client.call("delete_pantry_item", map[string]any{"name": "Free-range eggs"}, &deleted)
	if deleted.Deleted != "Free-range eggs" {
		test.Errorf("deleted = %+v", deleted)
	}
	if text := client.callError("get_pantry_item", map[string]any{"name": "Free-range eggs"}); !strings.Contains(text, "not found") {
		test.Errorf("error text = %q, want not found", text)
	}
}

func TestErrorsAreShownToTheModel(test *testing.T) {
	client := connect(test)
	client.call("record_shopping", map[string]any{"lines": []any{
		map[string]any{"name": "Rice", "quantity": 1, "unit": "kg"},
	}}, nil)

	tests := []struct {
		name      string
		tool      string
		arguments map[string]any
		wantText  string
	}{
		{"unit mismatch", "record_shopping", map[string]any{"lines": []any{map[string]any{"name": "Rice", "quantity": 500, "unit": "g"}}}, `tracked in "kg"`},
		{"unknown item", "record_usage", map[string]any{"lines": []any{map[string]any{"name": "Saffron", "quantity": 1}}}, "not found"},
		{"bad reason", "record_waste", map[string]any{"lines": []any{map[string]any{"name": "Rice", "quantity": 1, "reason": "meh"}}}, "reason must be one of"},
	}
	for _, testCase := range tests {
		test.Run(testCase.name, func(test *testing.T) {
			client.test = test
			if text := client.callError(testCase.tool, testCase.arguments); !strings.Contains(text, testCase.wantText) {
				test.Errorf("text = %q, want it to contain %q", text, testCase.wantText)
			}
		})
	}

	test.Run("internal errors are hidden", func(test *testing.T) {
		client.test = test
		client.store.Close()
		text := client.callError("list_pantry", map[string]any{})
		if text != "internal error" {
			test.Errorf("text = %q, want internal error", text)
		}
	})
}
