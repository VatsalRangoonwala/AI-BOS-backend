package notifications

import (
	"context"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
)

// RegisterOutboxHandlers wires all notification projection and external delivery handlers onto an outbox worker.
func (s *Service) RegisterOutboxHandlers(w *outbox.Worker) {
	w.Register("inventory.low", s.HandleInventoryLow)
	w.Register("order.confirmed", s.HandleOrderUpdated)
	w.Register("order.processing", s.HandleOrderUpdated)
	w.Register("order.completed", s.HandleOrderUpdated)
	w.Register("order.cancelled", s.HandleOrderUpdated)
	w.Register("payment.recorded", s.HandlePaymentRecorded)
	w.Register("invoice.overdue", s.HandleInvoiceOverdue)
	w.Register("member.invited", s.HandleMemberInvited)
	w.Register("invoice.shared", s.HandleInvoiceShared)
	w.Register("payment_reminder.requested", func(ctx context.Context, ev outbox.Event) error {
		return s.HandlePaymentReminder(ctx, ev)
	})
	w.Register("payment_reminder.scheduled", func(ctx context.Context, ev outbox.Event) error {
		return s.HandlePaymentReminder(ctx, ev)
	})
	w.Register("subscription.changed", s.HandleSubscriptionChanged)
}
