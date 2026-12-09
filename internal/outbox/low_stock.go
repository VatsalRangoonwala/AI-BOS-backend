package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// EmitLowStockIfCrossedTx inserts an inventory.low outbox event when available stock
// crosses into or below reorder_level (or hits zero) during a stock-reducing transaction.
func EmitLowStockIfCrossedTx(
	ctx context.Context,
	tx pgx.Tx,
	businessID string,
	productID string,
	prevAvailable int,
	newAvailable int,
	newOnHand int,
	newReserved int,
	now time.Time,
) error {
	if newAvailable >= prevAvailable {
		return nil
	}

	var name, sku string
	var reorderLevel int
	if err := tx.QueryRow(ctx, `
		SELECT name, sku, reorder_level
		FROM products
		WHERE id = $1 AND business_id = $2
	`, productID, businessID).Scan(&name, &sku, &reorderLevel); err != nil {
		return fmt.Errorf("load product reorder level for low stock alert: %w", err)
	}

	crossedThreshold := prevAvailable > reorderLevel && newAvailable <= reorderLevel
	crossedOutOfStock := prevAvailable > 0 && newAvailable <= 0
	if !crossedThreshold && !crossedOutOfStock {
		return nil
	}

	payloadBytes, err := json.Marshal(map[string]any{
		"productId":    productID,
		"productName":  name,
		"sku":          sku,
		"onHand":       newOnHand,
		"reserved":     newReserved,
		"available":    newAvailable,
		"reorderLevel": reorderLevel,
	})
	if err != nil {
		payloadBytes = []byte("{}")
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox_events (
			id, business_id, aggregate_type, aggregate_id, event_type, payload, available_at, created_at
		) VALUES ($1, $2, 'product', $3, 'inventory.low', $4, $5, $5)
	`, uuid.NewString(), businessID, productID, payloadBytes, now.UTC()); err != nil {
		return fmt.Errorf("insert inventory.low outbox event: %w", err)
	}
	return nil
}
