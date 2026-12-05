package db

import (
	"context"
	"fmt"
)

// WasteReport totals what was discarded between From and To, inclusive.
type WasteReport struct {
	From           string `json:"from"`
	To             string `json:"to"`
	TotalCostCents int64  `json:"total_cost_cents"`
	// UnknownCostCount counts discards from batches with no price, which
	// TotalCostCents can't include.
	UnknownCostCount int         `json:"unknown_cost_count"`
	Lines            []WasteLine `json:"lines"`
}

// WasteLine is the total discarded for one item and reason.
type WasteLine struct {
	ItemName         string  `json:"item_name"`
	Unit             string  `json:"unit"`
	Reason           string  `json:"reason"`
	Quantity         float64 `json:"quantity"`
	CostCents        int64   `json:"cost_cents"`
	UnknownCostCount int     `json:"unknown_cost_count"`
}

func (store *Store) WasteReport(ctx context.Context, from, to string) (WasteReport, error) {
	rows, err := store.sqlDB.QueryContext(ctx, `
		SELECT item_name, unit, COALESCE(reason, 'other'),
			SUM(quantity), SUM(COALESCE(cost_cents, 0)), SUM(cost_cents IS NULL)
		FROM stock_events
		WHERE kind = 'discard' AND occurred_on BETWEEN ? AND ?
		GROUP BY item_name COLLATE NOCASE, unit, reason
		ORDER BY SUM(COALESCE(cost_cents, 0)) DESC, item_name COLLATE NOCASE`,
		from, to)
	if err != nil {
		return WasteReport{}, fmt.Errorf("query waste: %w", err)
	}
	defer rows.Close()

	report := WasteReport{From: from, To: to, Lines: []WasteLine{}}
	for rows.Next() {
		var line WasteLine
		if err := rows.Scan(&line.ItemName, &line.Unit, &line.Reason,
			&line.Quantity, &line.CostCents, &line.UnknownCostCount); err != nil {
			return WasteReport{}, fmt.Errorf("scan waste: %w", err)
		}
		line.Quantity = roundQuantity(line.Quantity)
		report.TotalCostCents += line.CostCents
		report.UnknownCostCount += line.UnknownCostCount
		report.Lines = append(report.Lines, line)
	}
	if err := rows.Err(); err != nil {
		return WasteReport{}, fmt.Errorf("iterate waste: %w", err)
	}
	return report, nil
}
