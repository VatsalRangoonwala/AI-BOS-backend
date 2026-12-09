//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/analytics"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/notifications"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/google/uuid"
)

type dashboardSummaryEnvelope struct {
	Data analytics.DashboardSummary `json:"data"`
}

type salesAnalyticsEnvelope struct {
	Data analytics.SalesAnalytics `json:"data"`
}

type inventoryAnalyticsEnvelope struct {
	Data analytics.InventoryAnalytics `json:"data"`
}

type customerAnalyticsEnvelope struct {
	Data analytics.CustomerAnalytics `json:"data"`
}

type notificationListEnvelope struct {
	Data struct {
		Notifications []notifications.Notification `json:"notifications"`
		UnreadCount   int                          `json:"unreadCount"`
		NextCursor    *string                      `json:"nextCursor"`
	} `json:"data"`
}

type notificationDetailEnvelope struct {
	Data notifications.Notification `json:"data"`
}

type preferencesEnvelope struct {
	Data notifications.NotificationPreferences `json:"data"`
}

type deliveryListEnvelope struct {
	Data struct {
		Deliveries []notifications.NotificationDelivery `json:"deliveries"`
		NextCursor *string                              `json:"nextCursor"`
	} `json:"data"`
}

type outboxListEnvelope struct {
	Data struct {
		Events     []notifications.OutboxEventSummary `json:"events"`
		NextCursor *string                            `json:"nextCursor"`
	} `json:"data"`
}

func TestAnalyticsAndNotificationsEndToEnd(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("alice_p4a_%s@example.com", suffix)
	bobEmail := fmt.Sprintf("bob_p4a_%s@example.com", suffix)
	carolEmail := fmt.Sprintf("carol_staff_%s@example.com", suffix)

	// Register Alice (Owner), Bob (Separate Tenant), and Carol (to invite as Staff into Alice's business)
	aliceReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        aliceEmail,
		"password":     "PasswordAlice123!",
		"fullName":     "Alice Owner",
		"businessName": "Alice Electronics",
	})
	if aliceReg.Code != http.StatusCreated {
		t.Fatalf("alice register = %d: %s", aliceReg.Code, aliceReg.Body.String())
	}
	var aliceAuth authResponseEnvelope
	_ = json.Unmarshal(aliceReg.Body.Bytes(), &aliceAuth)
	aliceToken := aliceAuth.Data.AccessToken

	aliceMe := doRequest(t, handler, http.MethodGet, "/api/v1/me", aliceToken, nil)
	var aliceMeResp meResponseEnvelope
	_ = json.Unmarshal(aliceMe.Body.Bytes(), &aliceMeResp)
	aliceBizID := aliceMeResp.Data.Memberships[0].BusinessID

	bobReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        bobEmail,
		"password":     "PasswordBob123!",
		"fullName":     "Bob Owner",
		"businessName": "Bob Stores",
	})
	if bobReg.Code != http.StatusCreated {
		t.Fatalf("bob register = %d: %s", bobReg.Code, bobReg.Body.String())
	}
	var bobAuth authResponseEnvelope
	_ = json.Unmarshal(bobReg.Body.Bytes(), &bobAuth)
	bobToken := bobAuth.Data.AccessToken

	bobMe := doRequest(t, handler, http.MethodGet, "/api/v1/me", bobToken, nil)
	var bobMeResp meResponseEnvelope
	_ = json.Unmarshal(bobMe.Body.Bytes(), &bobMeResp)
	bobBizID := bobMeResp.Data.Memberships[0].BusinessID

	carolReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        carolEmail,
		"password":     "PasswordCarol123!",
		"fullName":     "Carol Staff",
		"businessName": "Carol Personal",
	})
	if carolReg.Code != http.StatusCreated {
		t.Fatalf("carol register = %d: %s", carolReg.Code, carolReg.Body.String())
	}
	var carolAuth authResponseEnvelope
	_ = json.Unmarshal(carolReg.Body.Bytes(), &carolAuth)
	carolToken := carolAuth.Data.AccessToken

	// Invite Carol as staff and activate her membership
	inviteRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invitations", aliceToken, map[string]string{
		"email": carolEmail,
		"role":  "staff",
	})
	if inviteRec.Code != http.StatusCreated {
		t.Fatalf("invite carol = %d: %s", inviteRec.Code, inviteRec.Body.String())
	}
	var inviteMember struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(inviteRec.Body.Bytes(), &inviteMember)

	activateRec := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/members/"+inviteMember.Data.ID, aliceToken, map[string]string{
		"status": "active",
	})
	if activateRec.Code != http.StatusOK {
		t.Fatalf("activate carol = %d: %s", activateRec.Code, activateRec.Body.String())
	}

	// Seed customers and products (one low-stock-triggering product, one out-of-stock product)
	cust1Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name":  "Rahul Sharma",
		"phone": "+919876543210",
		"email": "rahul.sharma@example.com",
	})
	if cust1Rec.Code != http.StatusCreated {
		t.Fatalf("create customer = %d: %s", cust1Rec.Code, cust1Rec.Body.String())
	}
	var cust1 customerEnvelope
	_ = json.Unmarshal(cust1Rec.Body.Bytes(), &cust1)
	customerID := cust1.Data.ID

	prod1Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
		"name":           "Earphones Pro",
		"sku":            "EAR-" + suffix,
		"category":       "Audio",
		"salePriceMinor": 150000,
		"costPriceMinor": 90000,
		"reorderLevel":   5,
		"initialStock":   10,
	})
	if prod1Rec.Code != http.StatusCreated {
		t.Fatalf("create prod1 = %d: %s", prod1Rec.Code, prod1Rec.Body.String())
	}
	var prod1 productEnvelope
	_ = json.Unmarshal(prod1Rec.Body.Bytes(), &prod1)
	prod1ID := prod1.Data.ID

	prod2Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
		"name":           "USB-C Cable",
		"sku":            "CBL-" + suffix,
		"category":       "Accessories",
		"salePriceMinor": 50000,
		"costPriceMinor": 20000,
		"reorderLevel":   3,
		"initialStock":   0,
	})
	if prod2Rec.Code != http.StatusCreated {
		t.Fatalf("create prod2 = %d: %s", prod2Rec.Code, prod2Rec.Body.String())
	}

	// Create & complete an order for 3 Earphones (450000 minor) -> remaining stock 7 (above reorderLevel 5)
	ordRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, map[string]any{
		"customerId": customerID,
		"status":     "draft",
		"items":      []map[string]any{{"productId": prod1ID, "quantity": 3}},
	})
	if ordRec.Code != http.StatusCreated {
		t.Fatalf("create order = %d: %s", ordRec.Code, ordRec.Body.String())
	}
	var ordEnv orderEnvelope
	_ = json.Unmarshal(ordRec.Body.Bytes(), &ordEnv)
	orderID := ordEnv.Data.ID

	if rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/confirm", aliceToken, nil, map[string]string{"If-Match": `"1"`}); rec.Code != http.StatusOK {
		t.Fatalf("confirm order = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/complete", aliceToken, nil, map[string]string{"If-Match": `"2"`}); rec.Code != http.StatusOK {
		t.Fatalf("complete order = %d: %s", rec.Code, rec.Body.String())
	}

	// Create & issue order-linked invoice (450000), plus partial payment (200000)
	inv1Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
		"customerId": customerID,
		"orderId":    orderID,
	})
	if inv1Rec.Code != http.StatusCreated {
		t.Fatalf("create inv1 = %d: %s", inv1Rec.Code, inv1Rec.Body.String())
	}
	var inv1 invoiceEnvelope
	_ = json.Unmarshal(inv1Rec.Body.Bytes(), &inv1)
	if rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv1.Data.ID+"/issue", aliceToken, nil, map[string]string{"If-Match": `"1"`}); rec.Code != http.StatusOK {
		t.Fatalf("issue inv1 = %d: %s", rec.Code, rec.Body.String())
	}

	payRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
		"customerId":  customerID,
		"invoiceId":   inv1.Data.ID,
		"amountMinor": 200000,
		"method":      "upi",
	})
	if payRec.Code != http.StatusCreated {
		t.Fatalf("record payment = %d: %s", payRec.Code, payRec.Body.String())
	}

	// Issue a standalone invoice for 3 Earphones (450000) -> stock drops 7 -> 4 (crosses reorderLevel 5 -> emits inventory.low!)
	inv2Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
		"customerId": customerID,
		"items":      []map[string]any{{"productId": prod1ID, "quantity": 3}},
	})
	if inv2Rec.Code != http.StatusCreated {
		t.Fatalf("create inv2 = %d: %s", inv2Rec.Code, inv2Rec.Body.String())
	}
	var inv2 invoiceEnvelope
	_ = json.Unmarshal(inv2Rec.Body.Bytes(), &inv2)
	if rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv2.Data.ID+"/issue", aliceToken, nil, map[string]string{"If-Match": `"1"`}); rec.Code != http.StatusOK {
		t.Fatalf("issue inv2 = %d: %s", rec.Code, rec.Body.String())
	}

	t.Run("Dashboard Summary, Sales, Inventory, Customers & Cache Invalidation", func(t *testing.T) {
		sumRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/summary", aliceToken, nil)
		if sumRec.Code != http.StatusOK {
			t.Fatalf("summary = %d: %s", sumRec.Code, sumRec.Body.String())
		}
		var sumEnv dashboardSummaryEnvelope
		_ = json.Unmarshal(sumRec.Body.Bytes(), &sumEnv)
		s := sumEnv.Data
		// Gross sales = 450000 + 450000 = 900000; Collected = 200000; Outstanding = 700000
		if s.GrossSalesMinor != 900000 || s.CollectedMinor != 200000 || s.OutstandingMinor != 700000 {
			t.Fatalf("unexpected summary financials: gross=%d collected=%d outstanding=%d", s.GrossSalesMinor, s.CollectedMinor, s.OutstandingMinor)
		}
		if s.TodaySalesGrowthPercent != 100 || s.CollectedGrowthPercent != 100 {
			t.Fatalf("unexpected growth percents: today=%v collected=%v", s.TodaySalesGrowthPercent, s.CollectedGrowthPercent)
		}
		var trendOutstanding int64
		for _, pt := range s.RevenueTrend {
			trendOutstanding += pt.OutstandingMinor
		}
		if trendOutstanding != 700000 {
			t.Fatalf("trend outstanding sum = %d, want 700000", trendOutstanding)
		}
		if s.LowStockCount != 1 || s.OutOfStockCount != 1 || s.StockAlertCount != 2 {
			t.Fatalf("unexpected stock counts: low=%d out=%d total=%d", s.LowStockCount, s.OutOfStockCount, s.StockAlertCount)
		}
		// Remaining Earphones stock = 4 -> retail = 4*150000 = 600000, cost = 4*90000 = 360000
		if s.InventoryRetailValueMinor != 600000 || s.InventoryCostValueMinor != 360000 {
			t.Fatalf("unexpected inventory valuation: retail=%d cost=%d", s.InventoryRetailValueMinor, s.InventoryCostValueMinor)
		}
		if len(s.RevenueTrend) != 30 || len(s.TopProducts) == 0 || len(s.RecentOrders) == 0 || len(s.Insights) == 0 {
			t.Fatalf("expected non-empty trend/products/orders/insights: trend=%d", len(s.RevenueTrend))
		}

		// Create another standalone invoice (1 Earphone = 150000) and verify Redis cache is immediately invalidated!
		inv3Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
			"customerId": customerID,
			"items":      []map[string]any{{"productId": prod1ID, "quantity": 1}},
		})
		var inv3 invoiceEnvelope
		_ = json.Unmarshal(inv3Rec.Body.Bytes(), &inv3)
		if rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv3.Data.ID+"/issue", aliceToken, nil, map[string]string{"If-Match": `"1"`}); rec.Code != http.StatusOK {
			t.Fatalf("issue inv3 = %d: %s", rec.Code, rec.Body.String())
		}

		sumAfterRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/summary", aliceToken, nil)
		var sumAfter dashboardSummaryEnvelope
		_ = json.Unmarshal(sumAfterRec.Body.Bytes(), &sumAfter)
		if sumAfter.Data.GrossSalesMinor != 1050000 {
			t.Fatalf("expected cache invalidation after invoice issue -> gross=1050000, got %d", sumAfter.Data.GrossSalesMinor)
		}

		// Sales analytics across granularities
		for _, gran := range []string{"day", "week", "month"} {
			salesRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/sales?granularity="+gran, aliceToken, nil)
			if salesRec.Code != http.StatusOK {
				t.Fatalf("sales %s = %d: %s", gran, salesRec.Code, salesRec.Body.String())
			}
			var salesEnv salesAnalyticsEnvelope
			_ = json.Unmarshal(salesRec.Body.Bytes(), &salesEnv)
			if salesEnv.Data.GrossSalesMinor != 1050000 || len(salesEnv.Data.CategoryBreakdown) == 0 {
				t.Fatalf("unexpected sales %s analytics: %+v", gran, salesEnv.Data)
			}
		}

		// Inventory analytics (default 30-day window + custom 7-day window for fast-moving velocity)
		invAnalRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/inventory", aliceToken, nil)
		if invAnalRec.Code != http.StatusOK {
			t.Fatalf("inventory analytics = %d: %s", invAnalRec.Code, invAnalRec.Body.String())
		}
		var invAnal inventoryAnalyticsEnvelope
		_ = json.Unmarshal(invAnalRec.Body.Bytes(), &invAnal)
		if invAnal.Data.TotalProducts != 2 || len(invAnal.Data.ByCategory) != 2 || invAnal.Data.LowStockCount != 1 || invAnal.Data.OutOfStockCount != 1 {
			t.Fatalf("unexpected inventory analytics: %+v", invAnal.Data)
		}
		sevenDaysAgo := time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02")
		invFastRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/inventory?from="+sevenDaysAgo, aliceToken, nil)
		if invFastRec.Code != http.StatusOK {
			t.Fatalf("inventory 7d analytics = %d: %s", invFastRec.Code, invFastRec.Body.String())
		}
		var invFast inventoryAnalyticsEnvelope
		_ = json.Unmarshal(invFastRec.Body.Bytes(), &invFast)
		if invFast.Data.FastMovingCount != 1 {
			t.Fatalf("expected FastMovingCount=1 in 7d window, got %+v", invFast.Data)
		}

		// Customer analytics (Carol staff can also read analytics)
		custAnalRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/dashboard/customers", carolToken, nil)
		if custAnalRec.Code != http.StatusOK {
			t.Fatalf("staff customer analytics = %d: %s", custAnalRec.Code, custAnalRec.Body.String())
		}
		var custAnal customerAnalyticsEnvelope
		_ = json.Unmarshal(custAnalRec.Body.Bytes(), &custAnal)
		if custAnal.Data.TotalCustomers != 1 || custAnal.Data.ReturningCustomers != 1 || custAnal.Data.TotalBilledMinor != 1050000 {
			t.Fatalf("unexpected customer analytics: %+v", custAnal.Data)
		}
	})

	t.Run("Outbox Worker Projects Notifications, Enforces Preferences/OptIn & Supports Replay", func(t *testing.T) {
		// Trigger a WhatsApp share BEFORE opt-in (should be suppressed) and an Email share (should succeed)
		if rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv1.Data.ID+"/share", aliceToken, map[string]string{
			"channel": "whatsapp",
		}); rec.Code != http.StatusOK {
			t.Fatalf("share whatsapp = %d: %s", rec.Code, rec.Body.String())
		}
		if rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv2.Data.ID+"/share", aliceToken, map[string]string{
			"channel": "email",
		}); rec.Code != http.StatusOK {
			t.Fatalf("share email = %d: %s", rec.Code, rec.Body.String())
		}

		// Create an immediate email reminder
		remRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders", aliceToken, map[string]any{
			"invoiceId": inv2.Data.ID,
			"channel":   "email",
		})
		if remRec.Code != http.StatusCreated {
			t.Fatalf("create email reminder = %d: %s", remRec.Code, remRec.Body.String())
		}

		// Run outbox worker with all Phase 4A handlers registered
		notifRepo := notifications.NewRepository(db.RawPool())
		notifSvc := notifications.NewService(notifRepo, notifications.NewProviderBundle(config.NotificationConfig{HTTPTimeout: 2 * time.Second}, true))
		w := outbox.NewWorker(outbox.NewPostgresStore(db.RawPool()), slog.New(slog.NewTextHandler(io.Discard, nil)))
		notifSvc.RegisterOutboxHandlers(w)

		for i := 0; i < 15; i++ {
			processed, err := w.ProcessOnce(context.Background())
			if err != nil {
				t.Fatalf("worker ProcessOnce: %v", err)
			}
			if processed == 0 {
				break
			}
		}

		// Notifications feed should have low_stock_alert (deduped to 1!), order_updated, payment_received, team_activity
		listRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notifications", aliceToken, nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("list notifications = %d: %s", listRec.Code, listRec.Body.String())
		}
		var listEnv notificationListEnvelope
		_ = json.Unmarshal(listRec.Body.Bytes(), &listEnv)
		if listEnv.Data.UnreadCount < 4 || len(listEnv.Data.Notifications) < 4 {
			t.Fatalf("expected >=4 unread notifications, got unread=%d len=%d", listEnv.Data.UnreadCount, len(listEnv.Data.Notifications))
		}

		lowStockCount := 0
		var firstID string
		for _, n := range listEnv.Data.Notifications {
			if firstID == "" {
				firstID = n.ID
			}
			if n.Type == notifications.TypeLowStockAlert {
				lowStockCount++
			}
		}
		if lowStockCount != 1 {
			t.Fatalf("expected daily deduplicated low_stock_alert count = 1, got %d", lowStockCount)
		}

		// Mark one notification read, then unread, then mark-all read, then delete
		patchRead := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/notifications/"+firstID, aliceToken, map[string]bool{"isRead": true})
		if patchRead.Code != http.StatusOK {
			t.Fatalf("mark read = %d: %s", patchRead.Code, patchRead.Body.String())
		}
		var detailEnv notificationDetailEnvelope
		_ = json.Unmarshal(patchRead.Body.Bytes(), &detailEnv)
		if !detailEnv.Data.IsRead || detailEnv.Data.ReadAt == nil {
			t.Fatalf("expected isRead=true and readAt populated, got %+v", detailEnv.Data)
		}

		readAll := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/notifications/read-all", aliceToken, nil)
		if readAll.Code != http.StatusOK {
			t.Fatalf("read-all = %d: %s", readAll.Code, readAll.Body.String())
		}

		afterAll := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notifications?unreadOnly=true", aliceToken, nil)
		var afterEnv notificationListEnvelope
		_ = json.Unmarshal(afterAll.Body.Bytes(), &afterEnv)
		if afterEnv.Data.UnreadCount != 0 || len(afterEnv.Data.Notifications) != 0 {
			t.Fatalf("expected 0 unread notifications after read-all, got %+v", afterEnv.Data)
		}

		delRec := doRequest(t, handler, http.MethodDelete, "/api/v1/businesses/"+aliceBizID+"/notifications/"+firstID, aliceToken, nil)
		if delRec.Code != http.StatusOK {
			t.Fatalf("delete notification = %d: %s", delRec.Code, delRec.Body.String())
		}

		// Delivery logs: WhatsApp share was suppressed, Email share & reminder were sent, destinations are masked
		delivRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notification-deliveries", aliceToken, nil)
		if delivRec.Code != http.StatusOK {
			t.Fatalf("list deliveries = %d: %s", delivRec.Code, delivRec.Body.String())
		}
		var delivEnv deliveryListEnvelope
		_ = json.Unmarshal(delivRec.Body.Bytes(), &delivEnv)
		if len(delivEnv.Data.Deliveries) < 3 {
			t.Fatalf("expected >=3 delivery records, got %d", len(delivEnv.Data.Deliveries))
		}
		var sawSuppressedWA, sawSentEmail bool
		for _, d := range delivEnv.Data.Deliveries {
			if d.Channel == notifications.ChannelWhatsApp && d.Status == notifications.DeliverySuppressed {
				sawSuppressedWA = true
			}
			if d.Channel == notifications.ChannelEmail && d.Status == notifications.DeliverySent {
				sawSentEmail = true
				if d.DestinationMasked == "rahul.sharma@example.com" {
					t.Fatalf("destination was not masked: %q", d.DestinationMasked)
				}
			}
		}
		if !sawSuppressedWA || !sawSentEmail {
			t.Fatalf("expected suppressed WA and sent Email deliveries, got %+v", delivEnv.Data.Deliveries)
		}

		// Preferences update: enable WhatsApp + opt-in, then verify staff cannot mutate preferences
		prefGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notification-preferences", carolToken, nil)
		if prefGet.Code != http.StatusOK {
			t.Fatalf("staff get preferences = %d, want 200", prefGet.Code)
		}
		staffPatch := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/notification-preferences", carolToken, map[string]any{
			"whatsappEnabled": true,
		})
		if staffPatch.Code != http.StatusForbidden {
			t.Fatalf("staff patch preferences = %d, want 403", staffPatch.Code)
		}
		ownerPatch := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/notification-preferences", aliceToken, map[string]any{
			"whatsappEnabled": true,
			"whatsappOptedIn": true,
			"whatsappPhone":   "+919999888877",
		})
		if ownerPatch.Code != http.StatusOK {
			t.Fatalf("owner patch preferences = %d: %s", ownerPatch.Code, ownerPatch.Body.String())
		}
		var prefEnv preferencesEnvelope
		_ = json.Unmarshal(ownerPatch.Body.Bytes(), &prefEnv)
		if !prefEnv.Data.WhatsAppEnabled || !prefEnv.Data.WhatsAppOptedIn || prefEnv.Data.WhatsAppOptedInAt == nil {
			t.Fatalf("unexpected updated preferences: %+v", prefEnv.Data)
		}

		// Verify WhatsApp share AFTER opt-in succeeds and records a sent WhatsApp delivery
		if rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv1.Data.ID+"/share", aliceToken, map[string]string{
			"channel": "whatsapp",
		}); rec.Code != http.StatusOK {
			t.Fatalf("share whatsapp after opt-in = %d: %s", rec.Code, rec.Body.String())
		}
		for i := 0; i < 10; i++ {
			processed, err := w.ProcessOnce(context.Background())
			if err != nil {
				t.Fatalf("worker ProcessOnce after opt-in: %v", err)
			}
			if processed == 0 {
				break
			}
		}
		waDelivRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notification-deliveries?channel=whatsapp&status=sent", aliceToken, nil)
		if waDelivRec.Code != http.StatusOK {
			t.Fatalf("list sent whatsapp deliveries = %d: %s", waDelivRec.Code, waDelivRec.Body.String())
		}
		var waDelivEnv deliveryListEnvelope
		_ = json.Unmarshal(waDelivRec.Body.Bytes(), &waDelivEnv)
		if len(waDelivEnv.Data.Deliveries) != 1 || waDelivEnv.Data.Deliveries[0].DestinationMasked == "+919876543210" {
			t.Fatalf("expected 1 masked sent whatsapp delivery, got %+v", waDelivEnv.Data.Deliveries)
		}

		// Stock adjustment crossing reorder_level triggers inventory.low, but stockAlertsEnabled=false suppresses new alerts
		if rec := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/notification-preferences", aliceToken, map[string]any{
			"stockAlertsEnabled": false,
		}); rec.Code != http.StatusOK {
			t.Fatalf("disable stockAlertsEnabled = %d: %s", rec.Code, rec.Body.String())
		}
		prod3Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
			"name":           "Adapter 20W",
			"sku":            "ADP-" + suffix,
			"category":       "Power",
			"salePriceMinor": 80000,
			"costPriceMinor": 45000,
			"reorderLevel":   4,
			"initialStock":   6,
		})
		if prod3Rec.Code != http.StatusCreated {
			t.Fatalf("create prod3 = %d: %s", prod3Rec.Code, prod3Rec.Body.String())
		}
		var prod3 productEnvelope
		_ = json.Unmarshal(prod3Rec.Body.Bytes(), &prod3)
		if adj := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/inventory/adjustments", aliceToken, map[string]any{
			"productId": prod3.Data.ID,
			"quantity":  -3,
			"notes":     "Damaged stock",
		}); adj.Code != http.StatusOK {
			t.Fatalf("stock adjustment = %d: %s", adj.Code, adj.Body.String())
		}
		for i := 0; i < 10; i++ {
			processed, err := w.ProcessOnce(context.Background())
			if err != nil {
				t.Fatalf("worker ProcessOnce after stock adj: %v", err)
			}
			if processed == 0 {
				break
			}
		}
		lowList := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/notifications?category=inventory", aliceToken, nil)
		var lowListEnv notificationListEnvelope
		_ = json.Unmarshal(lowList.Body.Bytes(), &lowListEnv)
		// Still only the earlier Earphones alert (or 0 if firstID was it); Adapter 20W must not be added while disabled
		for _, n := range lowListEnv.Data.Notifications {
			if n.EntityID != nil && *n.EntityID == prod3.Data.ID {
				t.Fatalf("expected stockAlertsEnabled=false to suppress notification for %s", prod3.Data.ID)
			}
		}

		// Dead-letter outbox event visibility & replay
		dlID := uuid.NewString()
		if _, err := db.RawPool().Exec(context.Background(), `
			INSERT INTO outbox_events (
				id, business_id, aggregate_type, aggregate_id, event_type, payload,
				status, attempts, last_error, available_at, created_at
			) VALUES ($1, $2, 'payment', $3, 'payment.recorded', $4, 'dead_letter', 5, 'simulated outage', NOW(), NOW())
		`, dlID, aliceBizID, uuid.NewString(), `{"paymentNumber":"PAY-9999","customerId":"`+customerID+`","amountMinor":10000,"currency":"INR","method":"cash"}`); err != nil {
			t.Fatalf("seed dead_letter outbox event: %v", err)
		}

		// Staff blocked from outbox endpoints
		if rec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/outbox-events?status=dead_letter", carolToken, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("staff list outbox = %d, want 403", rec.Code)
		}

		outboxList := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/outbox-events?status=dead_letter", aliceToken, nil)
		if outboxList.Code != http.StatusOK {
			t.Fatalf("owner list outbox = %d: %s", outboxList.Code, outboxList.Body.String())
		}
		var obEnv outboxListEnvelope
		_ = json.Unmarshal(outboxList.Body.Bytes(), &obEnv)
		if len(obEnv.Data.Events) != 1 || obEnv.Data.Events[0].ID != dlID {
			t.Fatalf("expected 1 dead_letter event %s, got %+v", dlID, obEnv.Data.Events)
		}

		replayRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/outbox-events/"+dlID+"/replay", aliceToken, nil)
		if replayRec.Code != http.StatusOK {
			t.Fatalf("replay dead_letter = %d: %s", replayRec.Code, replayRec.Body.String())
		}
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("process replayed outbox event: %v", err)
		}

		_ = payments.ReminderSent
	})

	t.Run("Cross-Tenant Isolation Blocks Bob from Alice Analytics, Notifications, Deliveries & Outbox", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/dashboard/summary", nil},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/dashboard/sales", nil},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/dashboard/inventory", nil},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/dashboard/customers", nil},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/notifications", nil},
			{http.MethodPost, "/api/v1/businesses/" + aliceBizID + "/notifications/read-all", nil},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/notification-preferences", nil},
			{http.MethodPatch, "/api/v1/businesses/" + aliceBizID + "/notification-preferences", map[string]bool{"emailEnabled": false}},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/notification-deliveries", nil},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/outbox-events", nil},
			{http.MethodGet, "/api/v1/businesses/" + bobBizID + "/notifications/" + uuid.NewString(), nil},
		} {
			rec := doRequest(t, handler, tc.method, tc.path, bobToken, tc.body)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("bob %s %s = %d, want 403/404", tc.method, tc.path, rec.Code)
			}
		}
	})
}
