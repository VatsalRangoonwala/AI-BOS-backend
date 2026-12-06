//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/customers"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/payments"
)

type paymentEnvelope struct {
	Data payments.Payment `json:"data"`
}

type paymentListEnvelope struct {
	Data struct {
		Payments   []payments.Payment `json:"payments"`
		NextCursor *string            `json:"nextCursor"`
	} `json:"data"`
}

type reminderEnvelope struct {
	Data payments.PaymentReminder `json:"data"`
}

type reminderListEnvelope struct {
	Data struct {
		Reminders  []payments.PaymentReminder `json:"reminders"`
		NextCursor *string                    `json:"nextCursor"`
	} `json:"data"`
}

type ledgerEnvelope struct {
	Data customers.CustomerLedgerSummary `json:"data"`
}

func TestPaymentsAllocationsLedgerAndReminders(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("alice_pay_%s@example.com", suffix)
	bobEmail := fmt.Sprintf("bob_pay_%s@example.com", suffix)

	aliceReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        aliceEmail,
		"password":     "PasswordAlice123!",
		"fullName":     "Alice Owner",
		"businessName": "Alice Retail",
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
		"businessName": "Bob Retail",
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

	// Seed customers (primary + secondary) and product (price = 100000 minor = ₹1,000, stock = 20)
	cust1Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name":  "Rahul Kirana",
		"phone": "+919876500001",
		"email": "rahul@example.com",
	})
	if cust1Rec.Code != http.StatusCreated {
		t.Fatalf("create customer 1 = %d: %s", cust1Rec.Code, cust1Rec.Body.String())
	}
	var cust1 customerEnvelope
	_ = json.Unmarshal(cust1Rec.Body.Bytes(), &cust1)
	customerID := cust1.Data.ID

	cust2Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name":  "Other Customer",
		"phone": "+919876500002",
	})
	if cust2Rec.Code != http.StatusCreated {
		t.Fatalf("create customer 2 = %d: %s", cust2Rec.Code, cust2Rec.Body.String())
	}
	var cust2 customerEnvelope
	_ = json.Unmarshal(cust2Rec.Body.Bytes(), &cust2)
	otherCustomerID := cust2.Data.ID

	prodRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
		"name":           "Router Pro",
		"sku":            "RTR-" + suffix,
		"salePriceMinor": 100000,
		"costPriceMinor": 60000,
		"initialStock":   20,
	})
	if prodRec.Code != http.StatusCreated {
		t.Fatalf("create product = %d: %s", prodRec.Code, prodRec.Body.String())
	}
	var prod productEnvelope
	_ = json.Unmarshal(prodRec.Body.Bytes(), &prod)
	productID := prod.Data.ID

	// Create order + linked invoice 1 (total = 300000 = ₹3,000), standalone invoice 2 (total = 200000 = ₹2,000), and draft invoice 3 (excluded from ledger)
	ordRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, map[string]any{
		"customerId": customerID,
		"status":     "draft",
		"items":      []map[string]any{{"productId": productID, "quantity": 3}},
	})
	if ordRec.Code != http.StatusCreated {
		t.Fatalf("create order = %d: %s", ordRec.Code, ordRec.Body.String())
	}
	var ordEnv orderEnvelope
	_ = json.Unmarshal(ordRec.Body.Bytes(), &ordEnv)
	orderID := ordEnv.Data.ID

	if confirmRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/confirm", aliceToken, nil, map[string]string{"If-Match": `"1"`}); confirmRec.Code != http.StatusOK {
		t.Fatalf("confirm order = %d: %s", confirmRec.Code, confirmRec.Body.String())
	}

	inv1Create := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
		"customerId": customerID,
		"orderId":    orderID,
	})
	if inv1Create.Code != http.StatusCreated {
		t.Fatalf("create inv1 = %d: %s", inv1Create.Code, inv1Create.Body.String())
	}
	var inv1Env invoiceEnvelope
	_ = json.Unmarshal(inv1Create.Body.Bytes(), &inv1Env)
	inv1ID := inv1Env.Data.ID

	if issue1 := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv1ID+"/issue", aliceToken, nil, map[string]string{"If-Match": `"1"`}); issue1.Code != http.StatusOK {
		t.Fatalf("issue inv1 = %d: %s", issue1.Code, issue1.Body.String())
	}

	inv2Create := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
		"customerId": customerID,
		"items":      []map[string]any{{"productId": productID, "quantity": 2}},
	})
	if inv2Create.Code != http.StatusCreated {
		t.Fatalf("create inv2 = %d: %s", inv2Create.Code, inv2Create.Body.String())
	}
	var inv2Env invoiceEnvelope
	_ = json.Unmarshal(inv2Create.Body.Bytes(), &inv2Env)
	inv2ID := inv2Env.Data.ID
	if issue2 := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv2ID+"/issue", aliceToken, nil, map[string]string{"If-Match": `"1"`}); issue2.Code != http.StatusOK {
		t.Fatalf("issue inv2 = %d: %s", issue2.Code, issue2.Body.String())
	}

	draftCreate := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
		"customerId": customerID,
		"items":      []map[string]any{{"productId": productID, "quantity": 1}},
	})
	if draftCreate.Code != http.StatusCreated {
		t.Fatalf("create draft = %d: %s", draftCreate.Code, draftCreate.Body.String())
	}
	var draftEnv invoiceEnvelope
	_ = json.Unmarshal(draftCreate.Body.Bytes(), &draftEnv)
	draftInvID := draftEnv.Data.ID

	var pay1ID, pay2ID string

	t.Run("Rejects Draft and Cross-Customer Allocations", func(t *testing.T) {
		draftPay := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
			"customerId":  customerID,
			"invoiceId":   draftInvID,
			"amountMinor": 50000,
			"method":      "cash",
		})
		if draftPay.Code != http.StatusConflict {
			t.Fatalf("draft invoice payment status = %d, want 409: %s", draftPay.Code, draftPay.Body.String())
		}

		mismatchPay := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
			"customerId":  otherCustomerID,
			"invoiceId":   inv1ID,
			"amountMinor": 50000,
			"method":      "upi",
		})
		if mismatchPay.Code != http.StatusUnprocessableEntity {
			t.Fatalf("cross-customer invoice payment status = %d, want 422: %s", mismatchPay.Code, mismatchPay.Body.String())
		}
	})

	t.Run("Partial Payment Updates Invoice & Order Status, Supports Idempotency, Blocks Void", func(t *testing.T) {
		idemKey := "pay1-" + suffix
		payload := map[string]any{
			"customerId":  customerID,
			"invoiceId":   inv1ID,
			"amountMinor": 120000,
			"method":      "cash",
			"reference":   "RCPT-101",
			"notes":       "Part counter payment",
		}
		rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, payload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("record payment 1 = %d: %s", rec.Code, rec.Body.String())
		}
		var payEnv paymentEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &payEnv)
		pay1ID = payEnv.Data.ID
		if payEnv.Data.PaymentNumber != "PAY-1001" || payEnv.Data.AllocatedMinor != 120000 || payEnv.Data.UnallocatedMinor != 0 {
			t.Fatalf("unexpected pay1: %+v", payEnv.Data)
		}

		// Idempotent replay returns exact 201 without duplicating payment or double-paying invoice
		replay := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, payload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if replay.Code != http.StatusCreated {
			t.Fatalf("pay1 replay status = %d, want 201", replay.Code)
		}
		conflict := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
			"customerId":  customerID,
			"invoiceId":   inv1ID,
			"amountMinor": 130000,
			"method":      "cash",
		}, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if conflict.Code != http.StatusConflict {
			t.Fatalf("pay1 idempotency conflict = %d, want 409", conflict.Code)
		}

		// Verify inv1 is partially_paid with 180000 due, and linked order paymentStatus is partially_paid
		invGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv1ID, aliceToken, nil)
		var invAfter invoiceEnvelope
		_ = json.Unmarshal(invGet.Body.Bytes(), &invAfter)
		if invAfter.Data.Status != invoices.StatusPartiallyPaid || invAfter.Data.AmountPaidMinor != 120000 || invAfter.Data.BalanceDueMinor != 180000 {
			t.Fatalf("unexpected inv1 after partial payment: %+v", invAfter.Data)
		}

		ordGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID, aliceToken, nil)
		var ordAfter orderEnvelope
		_ = json.Unmarshal(ordGet.Body.Bytes(), &ordAfter)
		if ordAfter.Data.PaymentStatus != orders.PaymentStatusPartiallyPaid {
			t.Fatalf("order paymentStatus = %s, want partially_paid", ordAfter.Data.PaymentStatus)
		}

		// Cannot void an invoice with recorded payments
		voidRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+inv1ID+"/void", aliceToken, nil)
		if voidRec.Code != http.StatusConflict {
			t.Fatalf("void paid invoice status = %d, want 409", voidRec.Code)
		}
	})

	t.Run("Unallocated Payment, Multi-Invoice Split Allocation & Duplicate Guard", func(t *testing.T) {
		// Record ₹3,000 (300000) unallocated UPI payment -> leaves 20000 after settling inv1 (180000) + inv2 (100000)
		rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
			"customerId":  customerID,
			"amountMinor": 300000,
			"method":      "upi",
			"reference":   "UPI-999001",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("record unallocated payment = %d: %s", rec.Code, rec.Body.String())
		}
		var payEnv paymentEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &payEnv)
		pay2ID = payEnv.Data.ID
		if payEnv.Data.AllocatedMinor != 0 || payEnv.Data.UnallocatedMinor != 300000 {
			t.Fatalf("expected unallocated 300000, got %+v", payEnv.Data)
		}

		// unallocatedOnly=true lists pay2 but not pay1
		unallocList := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/payments?unallocatedOnly=true", aliceToken, nil)
		var listEnv paymentListEnvelope
		_ = json.Unmarshal(unallocList.Body.Bytes(), &listEnv)
		if len(listEnv.Data.Payments) != 1 || listEnv.Data.Payments[0].ID != pay2ID {
			t.Fatalf("unexpected unallocated list: %+v", listEnv.Data.Payments)
		}

		// Allocate 180000 to inv1 (settles inv1 completely -> paid) and 100000 to inv2 (partial -> 100000 due)
		allocRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments/"+pay2ID+"/allocations", aliceToken, map[string]any{
			"allocations": []map[string]any{
				{"invoiceId": inv1ID, "amountMinor": 180000},
				{"invoiceId": inv2ID, "amountMinor": 100000},
			},
		}, map[string]string{
			"If-Match":        `"1"`,
			"Idempotency-Key": "alloc2-" + suffix,
		})
		if allocRec.Code != http.StatusOK {
			t.Fatalf("allocate pay2 = %d: %s", allocRec.Code, allocRec.Body.String())
		}
		var allocEnv paymentEnvelope
		_ = json.Unmarshal(allocRec.Body.Bytes(), &allocEnv)
		if allocEnv.Data.AllocatedMinor != 280000 || allocEnv.Data.UnallocatedMinor != 20000 || allocEnv.Data.Version != 2 {
			t.Fatalf("unexpected pay2 after split allocation: %+v", allocEnv.Data)
		}

		// Duplicate allocation of pay2 to inv2 is rejected (409)
		dupAlloc := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments/"+pay2ID+"/allocations", aliceToken, map[string]any{
			"allocations": []map[string]any{
				{"invoiceId": inv2ID, "amountMinor": 10000},
			},
		}, map[string]string{"If-Match": `"2"`})
		if dupAlloc.Code != http.StatusConflict {
			t.Fatalf("duplicate (payment, invoice) allocation = %d, want 409", dupAlloc.Code)
		}

		// Linked order on inv1 is now paid
		ordGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID, aliceToken, nil)
		var ordAfter orderEnvelope
		_ = json.Unmarshal(ordGet.Body.Bytes(), &ordAfter)
		if ordAfter.Data.PaymentStatus != orders.PaymentStatusPaid {
			t.Fatalf("order paymentStatus = %s, want paid", ordAfter.Data.PaymentStatus)
		}
	})

	t.Run("Concurrent Allocations Cannot Overpay Invoice", func(t *testing.T) {
		// inv2 currently has 100000 due. Race two ₹80,000 payments against inv2 -> exactly one 201 and one 409.
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
					"customerId":  customerID,
					"invoiceId":   inv2ID,
					"amountMinor": 80000,
					"method":      "bank_transfer",
					"reference":   fmt.Sprintf("UTR-RACE-%d-%s", idx, suffix),
				})
				codes[idx] = rec.Code
			}(i)
		}
		wg.Wait()

		created, conflicted := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflicted++
			}
		}
		if created != 1 || conflicted != 1 {
			t.Fatalf("concurrent payment allocation codes = %v, want one 201 and one 409", codes)
		}

		// Settle the remaining 20000 on inv2 using pay2's remaining 20000? Remember pay2 already has an allocation row for inv2,
		// so pay2's remaining 20000 stays as unallocated customer credit for testing CustomerLedger!
	})

	t.Run("Real Customer Ledger Reflects Invoices, Payments, Unallocated Credit, and Running Balances", func(t *testing.T) {
		// Billed: inv1 (300000) + inv2 (200000) = 500000 (draftInv excluded)
		// Paid: pay1 (120000) + pay2 (300000) + winning race payment (80000) = 500000
		// Allocated on invoices: 120000 + 280000 + 80000 = 480000 -> Outstanding on open invoices = 20000, Unallocated credit = 20000
		rec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/customers/"+customerID+"/ledger", aliceToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get ledger = %d: %s", rec.Code, rec.Body.String())
		}
		var env ledgerEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		l := env.Data
		if l.TotalBilledMinor != 500000 || l.TotalPaidMinor != 500000 || l.AllocatedMinor != 480000 || l.UnallocatedCreditMinor != 20000 || l.OutstandingMinor != 20000 {
			t.Fatalf("unexpected ledger totals: %+v", l)
		}
		if len(l.Entries) != 5 {
			t.Fatalf("expected 5 ledger entries (2 invoices + 3 payments), got %d", len(l.Entries))
		}
		// Latest entry (index 0, newest-first) should end at runningBalanceMinor = 0 (500000 billed - 500000 paid)
		if l.Entries[0].RunningBalanceMinor != 0 {
			t.Fatalf("expected final running balance 0, got %d", l.Entries[0].RunningBalanceMinor)
		}

		// Customer detail endpoint also projects summary totals
		custGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/customers/"+customerID, aliceToken, nil)
		if custGet.Code != http.StatusOK {
			t.Fatalf("get customer = %d: %s", custGet.Code, custGet.Body.String())
		}
		var custEnv customerEnvelope
		_ = json.Unmarshal(custGet.Body.Bytes(), &custEnv)
		if custEnv.Data.TotalBilledMinor != 500000 || custEnv.Data.TotalPaidMinor != 500000 || custEnv.Data.OutstandingMinor != 20000 {
			t.Fatalf("unexpected customer summary totals: %+v", custEnv.Data)
		}
	})

	t.Run("Payment Reminders, Worker Settlement Auto-Cancel, and Overdue Sync", func(t *testing.T) {
		// Schedule a reminder for inv2 (currently 20000 due)
		future := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
		remCreate := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders", aliceToken, map[string]any{
			"invoiceId":    inv2ID,
			"channel":      "whatsapp",
			"scheduledFor": future,
		}, map[string]string{
			"Idempotency-Key": "rem-sched-" + suffix,
		})
		if remCreate.Code != http.StatusCreated {
			t.Fatalf("create scheduled reminder = %d: %s", remCreate.Code, remCreate.Body.String())
		}
		var remEnv reminderEnvelope
		_ = json.Unmarshal(remCreate.Body.Bytes(), &remEnv)
		schedRemID := remEnv.Data.ID
		if remEnv.Data.Status != payments.ReminderScheduled || remEnv.Data.OutstandingMinor != 20000 {
			t.Fatalf("unexpected scheduled reminder: %+v", remEnv.Data)
		}

		// Cancel scheduled reminder
		cancelRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders/"+schedRemID+"/cancel", aliceToken, nil)
		if cancelRec.Code != http.StatusOK {
			t.Fatalf("cancel reminder = %d: %s", cancelRec.Code, cancelRec.Body.String())
		}
		if again := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders/"+schedRemID+"/cancel", aliceToken, nil); again.Code != http.StatusConflict {
			t.Fatalf("double cancel reminder = %d, want 409", again.Code)
		}

		// Create another scheduled reminder, then pay off inv2 -> scheduled reminder is auto-cancelled
		rem2Create := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders", aliceToken, map[string]any{
			"invoiceId":    inv2ID,
			"channel":      "email",
			"scheduledFor": future,
		})
		if rem2Create.Code != http.StatusCreated {
			t.Fatalf("create second reminder = %d: %s", rem2Create.Code, rem2Create.Body.String())
		}
		var rem2Env reminderEnvelope
		_ = json.Unmarshal(rem2Create.Body.Bytes(), &rem2Env)
		rem2ID := rem2Env.Data.ID

		// Pay final 20000 on inv2
		finalPay := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payments", aliceToken, map[string]any{
			"customerId":  customerID,
			"invoiceId":   inv2ID,
			"amountMinor": 20000,
			"method":      "cash",
		})
		if finalPay.Code != http.StatusCreated {
			t.Fatalf("final pay inv2 = %d: %s", finalPay.Code, finalPay.Body.String())
		}

		// Reminder for inv2 must now be cancelled, and creating a new reminder on settled inv2 is rejected 409
		listRem := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/payment-reminders?invoiceId="+inv2ID, aliceToken, nil)
		var listRemEnv reminderListEnvelope
		_ = json.Unmarshal(listRem.Body.Bytes(), &listRemEnv)
		foundCancelled := false
		for _, r := range listRemEnv.Data.Reminders {
			if r.ID == rem2ID && r.Status == payments.ReminderCancelled {
				foundCancelled = true
			}
		}
		if !foundCancelled {
			t.Fatalf("expected rem2 %s to be auto-cancelled upon settlement; got %+v", rem2ID, listRemEnv.Data.Reminders)
		}

		settledRem := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders", aliceToken, map[string]any{
			"invoiceId": inv2ID,
			"channel":   "sms",
		})
		if settledRem.Code != http.StatusConflict {
			t.Fatalf("reminder on paid invoice = %d, want 409", settledRem.Code)
		}

		// Overdue order-linked invoice test: create order + backdated issued invoice -> SyncOverdueInvoices marks both overdue
		ord2Rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, map[string]any{
			"customerId": customerID,
			"status":     "draft",
			"items":      []map[string]any{{"productId": productID, "quantity": 1}},
		})
		var ord2 orderEnvelope
		_ = json.Unmarshal(ord2Rec.Body.Bytes(), &ord2)
		_ = doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+ord2.Data.ID+"/confirm", aliceToken, nil, map[string]string{"If-Match": `"1"`})

		pastDate := time.Now().UTC().Add(-72 * time.Hour).Format("2006-01-02")
		pastDue := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02")
		ovInvRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
			"customerId":  customerID,
			"orderId":     ord2.Data.ID,
			"invoiceDate": pastDate,
			"dueDate":     pastDue,
		})
		var ovInv invoiceEnvelope
		_ = json.Unmarshal(ovInvRec.Body.Bytes(), &ovInv)
		_ = doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+ovInv.Data.ID+"/issue", aliceToken, nil, map[string]string{"If-Match": `"1"`})

		payRepo := payments.NewRepository(db.RawPool())
		marked, err := payRepo.SyncOverdueInvoices(context.Background())
		if err != nil || marked < 1 {
			t.Fatalf("SyncOverdueInvoices marked=%d err=%v, want >=1", marked, err)
		}
		ord2AfterRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/orders/"+ord2.Data.ID, aliceToken, nil)
		var ord2After orderEnvelope
		_ = json.Unmarshal(ord2AfterRec.Body.Bytes(), &ord2After)
		if ord2After.Data.PaymentStatus != orders.PaymentStatusOverdue {
			t.Fatalf("overdue order paymentStatus = %s, want overdue", ord2After.Data.PaymentStatus)
		}

		// Drain outbox with payment handlers registered cleanly and verify scheduled->sent transition on open overdue invoice
		ovRemRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/payment-reminders", aliceToken, map[string]any{
			"invoiceId":    ovInv.Data.ID,
			"channel":      "email",
			"scheduledFor": future,
		})
		if ovRemRec.Code != http.StatusCreated {
			t.Fatalf("create overdue scheduled reminder = %d: %s", ovRemRec.Code, ovRemRec.Body.String())
		}
		var ovRemEnv reminderEnvelope
		_ = json.Unmarshal(ovRemRec.Body.Bytes(), &ovRemEnv)
		if err := payRepo.ProcessScheduledReminder(context.Background(), aliceBizID, ovRemEnv.Data.ID); err != nil {
			t.Fatalf("ProcessScheduledReminder open invoice: %v", err)
		}
		ovRemList := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/payment-reminders?invoiceId="+ovInv.Data.ID, aliceToken, nil)
		var ovRemListEnv reminderListEnvelope
		_ = json.Unmarshal(ovRemList.Body.Bytes(), &ovRemListEnv)
		if len(ovRemListEnv.Data.Reminders) != 1 || ovRemListEnv.Data.Reminders[0].Status != payments.ReminderSent {
			t.Fatalf("expected overdue reminder to transition scheduled->sent, got %+v", ovRemListEnv.Data.Reminders)
		}

		w := outbox.NewWorker(outbox.NewPostgresStore(db.RawPool()), slog.New(slog.NewTextHandler(io.Discard, nil)))
		w.Register("payment_reminder.scheduled", func(ctx context.Context, ev outbox.Event) error {
			return payRepo.ProcessScheduledReminder(ctx, ev.BusinessID, ev.AggregateID)
		})
		if _, err := w.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("worker ProcessOnce: %v", err)
		}
	})

	t.Run("Cross-Tenant Isolation Matrix Blocks Bob from Alice Payments, Ledger, and Reminders", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/v1/businesses/" + bobBizID + "/payments/" + pay1ID},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/payments/" + pay1ID},
			{http.MethodGet, "/api/v1/businesses/" + bobBizID + "/customers/" + customerID + "/ledger"},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/customers/" + customerID + "/ledger"},
			{http.MethodGet, "/api/v1/businesses/" + aliceBizID + "/payment-reminders"},
		} {
			rec := doRequest(t, handler, tc.method, tc.path, bobToken, nil)
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
				t.Fatalf("bob %s %s = %d, want 403/404", tc.method, tc.path, rec.Code)
			}
		}

		allocRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bobBizID+"/payments/"+pay2ID+"/allocations", bobToken, map[string]any{
			"allocations": []map[string]any{{"invoiceId": inv1ID, "amountMinor": 1000}},
		})
		if allocRec.Code != http.StatusNotFound {
			t.Fatalf("bob allocate alice payment = %d, want 404", allocRec.Code)
		}
	})
}
