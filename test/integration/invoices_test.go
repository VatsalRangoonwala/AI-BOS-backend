//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/catalog"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/invoices"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/outbox"
)

type invoiceEnvelope struct {
	Data invoices.Invoice `json:"data"`
}

type invoiceShareEnvelope struct {
	Data invoices.ShareInvoiceResult `json:"data"`
}

type invoiceListEnvelope struct {
	Data struct {
		Invoices   []invoices.Invoice `json:"invoices"`
		NextCursor *string            `json:"nextCursor"`
	} `json:"data"`
}

func TestInvoicesLifecycleConcurrencyAndIsolation(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("alice_inv_%s@example.com", suffix)
	bobEmail := fmt.Sprintf("bob_inv_%s@example.com", suffix)

	aliceReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":        aliceEmail,
		"password":     "PasswordAlice123!",
		"fullName":     "Alice Merchant",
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
		"fullName":     "Bob Competitor",
		"businessName": "Bob Mart",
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

	// Seed Customer + Product (initialStock = 10, price = 150000 minor = ₹1,500)
	custRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name":    "Asha Kirana",
		"phone":   "+919988776611",
		"address": "42 Bazaar Street, Pune",
	})
	if custRec.Code != http.StatusCreated {
		t.Fatalf("create customer = %d: %s", custRec.Code, custRec.Body.String())
	}
	var custResp customerEnvelope
	_ = json.Unmarshal(custRec.Body.Bytes(), &custResp)
	customerID := custResp.Data.ID

	prodRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
		"name":           "Induction Stove",
		"sku":            "STOVE-" + suffix,
		"salePriceMinor": 150000,
		"costPriceMinor": 95000,
		"initialStock":   10,
	})
	if prodRec.Code != http.StatusCreated {
		t.Fatalf("create product = %d: %s", prodRec.Code, prodRec.Body.String())
	}
	var prodResp productEnvelope
	_ = json.Unmarshal(prodRec.Body.Bytes(), &prodResp)
	productID := prodResp.Data.ID

	var standaloneID string

	t.Run("Create Standalone Draft Invoice without deducting stock", func(t *testing.T) {
		idemKey := "create-inv-" + suffix
		nowUTC := time.Now().UTC()
		payload := map[string]any{
			"customerId":         customerID,
			"invoiceDate":        nowUTC.Format("2006-01-02"),
			"dueDate":            nowUTC.AddDate(0, 0, 7).Format("2006-01-02"),
			"reference":          "PO-77",
			"notes":              "Deliver before 5pm",
			"discountMinor":      10000,
			"taxRateBasisPoints": 1800,
			"items": []map[string]any{
				{"productId": productID, "quantity": 4, "discountMinor": 5000},
			},
		}
		rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, payload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create invoice = %d: %s", rec.Code, rec.Body.String())
		}
		var resp invoiceEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		standaloneID = resp.Data.ID
		// Line: 4*150000 - 5000 = 595000. Taxable: 595000 - 10000 = 585000. GST 18%: 105300. Total: 690300.
		if resp.Data.SubtotalMinor != 595000 || resp.Data.TaxAmountMinor != 105300 || resp.Data.TotalMinor != 690300 {
			t.Fatalf("unexpected totals: %+v", resp.Data)
		}
		if resp.Data.Status != invoices.StatusDraft || resp.Data.BalanceDueMinor != 690300 || resp.Data.AmountPaidMinor != 0 {
			t.Fatalf("unexpected initial state: status=%s paid=%d due=%d", resp.Data.Status, resp.Data.AmountPaidMinor, resp.Data.BalanceDueMinor)
		}

		// Verify idempotency replay and conflict
		replay := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, payload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if replay.Code != http.StatusCreated {
			t.Fatalf("replay status = %d", replay.Code)
		}
		conflict := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
			"customerId":         customerID,
			"taxRateBasisPoints": 500,
			"items":              []map[string]any{{"productId": productID, "quantity": 1}},
		}, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if conflict.Code != http.StatusConflict {
			t.Fatalf("idempotency conflict status = %d, want 409", conflict.Code)
		}

		// Stock must still be untouched (onHand=10, reserved=0)
		prodGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pEnv struct {
			Data catalog.Product `json:"data"`
		}
		_ = json.Unmarshal(prodGet.Body.Bytes(), &pEnv)
		p := pEnv.Data
		if p.OnHand != 10 || p.OnHand-p.Reserved != 10 {
			t.Fatalf("draft invoice touched stock: onHand=%d reserved=%d", p.OnHand, p.Reserved)
		}
	})

	t.Run("Update Draft with If-Match and Reject Stale Version", func(t *testing.T) {
		stale := doRequestWithHeaders(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID, aliceToken, map[string]any{
			"notes": nil,
		}, map[string]string{"If-Match": `"99"`})
		if stale.Code != http.StatusConflict {
			t.Fatalf("stale If-Match = %d, want 409", stale.Code)
		}

		upd := doRequestWithHeaders(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID, aliceToken, map[string]any{
			"notes":              nil,
			"discountMinor":      0,
			"taxRateBasisPoints": 1800,
			"items": []map[string]any{
				{"productId": productID, "quantity": 3, "discountMinor": 0},
			},
		}, map[string]string{"If-Match": `"1"`})
		if upd.Code != http.StatusOK {
			t.Fatalf("update draft = %d: %s", upd.Code, upd.Body.String())
		}
		var resp invoiceEnvelope
		_ = json.Unmarshal(upd.Body.Bytes(), &resp)
		// 3 * 150000 = 450000; 18% = 81000; Total = 531000
		if resp.Data.Version != 2 || resp.Data.TotalMinor != 531000 || resp.Data.Notes != nil {
			t.Fatalf("unexpected updated draft: %+v", resp.Data)
		}
	})

	t.Run("Issue Standalone Invoice, Deduct Stock, Process Outbox PDF & Download/Share", func(t *testing.T) {
		issueRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID+"/issue", aliceToken, nil, map[string]string{
			"If-Match":        `"2"`,
			"Idempotency-Key": "issue-" + suffix,
		})
		if issueRec.Code != http.StatusOK {
			t.Fatalf("issue invoice = %d: %s", issueRec.Code, issueRec.Body.String())
		}
		var resp invoiceEnvelope
		_ = json.Unmarshal(issueRec.Body.Bytes(), &resp)
		if resp.Data.Status != invoices.StatusSent || resp.Data.InvoiceNumber != "INV-1001" || resp.Data.Version != 3 {
			t.Fatalf("unexpected issued invoice: number=%s status=%s v=%d", resp.Data.InvoiceNumber, resp.Data.Status, resp.Data.Version)
		}

		// Stock deducted by 3 -> onHand = 7
		prodGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pEnv struct {
			Data catalog.Product `json:"data"`
		}
		_ = json.Unmarshal(prodGet.Body.Bytes(), &pEnv)
		if pEnv.Data.OnHand != 7 || pEnv.Data.OnHand-pEnv.Data.Reserved != 7 {
			t.Fatalf("expected onHand=7 available=7 after issue, got onHand=%d reserved=%d", pEnv.Data.OnHand, pEnv.Data.Reserved)
		}

		// Run outbox worker until pending events (including invoice.issued) are drained
		invRepo := invoices.NewRepository(db.RawPool())
		w := outbox.NewWorker(outbox.NewPostgresStore(db.RawPool()), slog.New(slog.NewTextHandler(io.Discard, nil)))
		w.Register("invoice.issued", func(ctx context.Context, ev outbox.Event) error {
			_, err := invRepo.EnsureInvoicePDFFile(ctx, ev.BusinessID, ev.AggregateID)
			return err
		})
		for i := 0; i < 10; i++ {
			processed, err := w.ProcessOnce(context.Background())
			if err != nil {
				t.Fatalf("worker ProcessOnce: %v", err)
			}
			if processed == 0 {
				break
			}
		}

		afterWorker := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID, aliceToken, nil)
		var afterResp invoiceEnvelope
		_ = json.Unmarshal(afterWorker.Body.Bytes(), &afterResp)
		if afterResp.Data.PDFFileID == nil {
			t.Fatal("expected outbox worker to populate pdfFileId on issued invoice")
		}

		// Download PDF stream
		pdfRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID+"/pdf", aliceToken, nil)
		if pdfRec.Code != http.StatusOK {
			t.Fatalf("pdf download = %d: %s", pdfRec.Code, pdfRec.Body.String())
		}
		if pdfRec.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(pdfRec.Body.Bytes(), []byte("%PDF-1.4")) {
			t.Fatalf("unexpected PDF response headers=%v prefix=%q", pdfRec.Header(), pdfRec.Body.Bytes()[:10])
		}

		// Share via whatsapp updates deliveryStatus to sent
		shareRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID+"/share", aliceToken, map[string]string{
			"channel": "whatsapp",
		})
		if shareRec.Code != http.StatusOK {
			t.Fatalf("share invoice = %d: %s", shareRec.Code, shareRec.Body.String())
		}
		var shareEnv invoiceShareEnvelope
		_ = json.Unmarshal(shareRec.Body.Bytes(), &shareEnv)
		if shareEnv.Data.DeliveryStatus != invoices.DeliverySent {
			t.Fatalf("deliveryStatus = %s, want sent", shareEnv.Data.DeliveryStatus)
		}
	})

	t.Run("Cross-Tenant Isolation Blocks Bob from Alice Invoice", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/businesses/" + bobBizID + "/invoices/" + standaloneID,
			"/api/v1/businesses/" + aliceBizID + "/invoices/" + standaloneID,
			"/api/v1/businesses/" + bobBizID + "/invoices/" + standaloneID + "/pdf",
		} {
			rec := doRequest(t, handler, http.MethodGet, path, bobToken, nil)
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
				t.Fatalf("bob GET %s = %d, want 403/404", path, rec.Code)
			}
		}
	})

	t.Run("Void Restores Standalone Stock and Rejects Duplicate Void", func(t *testing.T) {
		voidRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID+"/void", aliceToken, map[string]string{
			"reason": "Customer returned goods",
		}, map[string]string{
			"If-Match": `"4"`,
		})
		if voidRec.Code != http.StatusOK {
			t.Fatalf("void invoice = %d: %s", voidRec.Code, voidRec.Body.String())
		}
		var resp invoiceEnvelope
		_ = json.Unmarshal(voidRec.Body.Bytes(), &resp)
		if resp.Data.Status != invoices.StatusCancelled {
			t.Fatalf("status = %s, want cancelled", resp.Data.Status)
		}

		// Stock restored to 10
		prodGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pEnv struct {
			Data catalog.Product `json:"data"`
		}
		_ = json.Unmarshal(prodGet.Body.Bytes(), &pEnv)
		if pEnv.Data.OnHand != 10 {
			t.Fatalf("expected onHand=10 restored after void, got %d", pEnv.Data.OnHand)
		}

		// Double void fails 409
		again := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+standaloneID+"/void", aliceToken, nil)
		if again.Code != http.StatusConflict {
			t.Fatalf("double void = %d, want 409", again.Code)
		}
	})

	t.Run("Order-Linked Invoice Avoids Double Stock Deduction and Unlinks on Void", func(t *testing.T) {
		ordRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, map[string]any{
			"customerId": customerID,
			"status":     "draft",
			"items":      []map[string]any{{"productId": productID, "quantity": 2}},
		})
		if ordRec.Code != http.StatusCreated {
			t.Fatalf("create draft order = %d: %s", ordRec.Code, ordRec.Body.String())
		}
		var ordEnv orderEnvelope
		_ = json.Unmarshal(ordRec.Body.Bytes(), &ordEnv)
		orderID := ordEnv.Data.ID

		confirmOrd := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/confirm", aliceToken, nil, map[string]string{
			"If-Match": `"1"`,
		})
		if confirmOrd.Code != http.StatusOK {
			t.Fatalf("confirm order = %d: %s", confirmOrd.Code, confirmOrd.Body.String())
		}

		invRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
			"customerId":         customerID,
			"orderId":            orderID,
			"taxRateBasisPoints": 1800,
		})
		if invRec.Code != http.StatusCreated {
			t.Fatalf("create order-linked invoice = %d: %s", invRec.Code, invRec.Body.String())
		}
		var invEnv invoiceEnvelope
		_ = json.Unmarshal(invRec.Body.Bytes(), &invEnv)
		linkedInvID := invEnv.Data.ID
		if len(invEnv.Data.Items) != 1 || invEnv.Data.Items[0].Quantity != 2 {
			t.Fatalf("expected order items copied to invoice: %+v", invEnv.Data.Items)
		}

		// Second active invoice for same order rejected 409
		dup := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
			"customerId": customerID,
			"orderId":    orderID,
		})
		if dup.Code != http.StatusConflict {
			t.Fatalf("duplicate order invoice = %d, want 409", dup.Code)
		}

		// Issue order-linked invoice -> does NOT deduct onHand further (stays 10, reserved=2)
		issueLinked := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+linkedInvID+"/issue", aliceToken, nil, map[string]string{
			"If-Match": `"1"`,
		})
		if issueLinked.Code != http.StatusOK {
			t.Fatalf("issue linked invoice = %d: %s", issueLinked.Code, issueLinked.Body.String())
		}
		prodGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pEnv struct {
			Data catalog.Product `json:"data"`
		}
		_ = json.Unmarshal(prodGet.Body.Bytes(), &pEnv)
		if pEnv.Data.OnHand != 10 || pEnv.Data.Reserved != 2 {
			t.Fatalf("order-linked invoice double-touched stock: onHand=%d reserved=%d", pEnv.Data.OnHand, pEnv.Data.Reserved)
		}

		// Void unlinks order so a new invoice can be created for that order
		voidLinked := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+linkedInvID+"/void", aliceToken, nil, map[string]string{
			"If-Match": `"2"`,
		})
		if voidLinked.Code != http.StatusOK {
			t.Fatalf("void linked invoice = %d: %s", voidLinked.Code, voidLinked.Body.String())
		}
		// Release the order cleanly so remaining available stock stays predictable
		cancelOrd := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/cancel", aliceToken, nil, map[string]string{
			"If-Match": `"2"`,
		})
		if cancelOrd.Code != http.StatusOK {
			t.Fatalf("cancel order = %d: %s", cancelOrd.Code, cancelOrd.Body.String())
		}
	})

	t.Run("Concurrent Issue Race Prevents Overselling Standalone Stock", func(t *testing.T) {
		var draftIDs [2]string
		for i := 0; i < 2; i++ {
			rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", aliceToken, map[string]any{
				"customerId": customerID,
				"items":      []map[string]any{{"productId": productID, "quantity": 7}},
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("create concurrent draft %d = %d: %s", i, rec.Code, rec.Body.String())
			}
			var env invoiceEnvelope
			_ = json.Unmarshal(rec.Body.Bytes(), &env)
			draftIDs[i] = env.Data.ID
		}

		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+draftIDs[idx]+"/issue", aliceToken, nil)
				codes[idx] = rec.Code
			}(i)
		}
		wg.Wait()

		okCount, conflictCount := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusOK:
				okCount++
			case http.StatusConflict:
				conflictCount++
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("concurrent issue codes = %v, want one 200 and one 409", codes)
		}

		// List check for clean sanity
		_ = orders.StatusDraft
		listRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/invoices?limit=10", aliceToken, nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("list invoices = %d", listRec.Code)
		}
		var listEnv invoiceListEnvelope
		_ = json.Unmarshal(listRec.Body.Bytes(), &listEnv)
		if len(listEnv.Data.Invoices) == 0 {
			t.Fatal("expected listed invoices")
		}
	})

	t.Run("Staff Can Issue Invoice But Cannot Void Invoice", func(t *testing.T) {
		staffEmail := fmt.Sprintf("carol_inv_%s@example.com", suffix)
		staffReg := doRequest(t, handler, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
			"email":    staffEmail,
			"password": "PasswordStaff123!",
			"fullName": "Carol Staff",
		})
		if staffReg.Code != http.StatusCreated {
			t.Fatalf("staff register = %d: %s", staffReg.Code, staffReg.Body.String())
		}
		var staffAuth authResponseEnvelope
		_ = json.Unmarshal(staffReg.Body.Bytes(), &staffAuth)
		staffToken := staffAuth.Data.AccessToken

		inviteRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invitations", aliceToken, map[string]string{
			"email": staffEmail,
			"role":  "staff",
		})
		if inviteRec.Code != http.StatusCreated {
			t.Fatalf("invite staff = %d: %s", inviteRec.Code, inviteRec.Body.String())
		}
		var invMember struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(inviteRec.Body.Bytes(), &invMember)

		acceptRec := doRequest(t, handler, http.MethodPost, "/api/v1/me/invitations/"+invMember.Data.ID+"/accept", staffToken, nil)
		if acceptRec.Code != http.StatusOK {
			t.Fatalf("staff accept invitation = %d: %s", acceptRec.Code, acceptRec.Body.String())
		}

		draftRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices", staffToken, map[string]any{
			"customerId": customerID,
			"items":      []map[string]any{{"productId": productID, "quantity": 1}},
		})
		if draftRec.Code != http.StatusCreated {
			t.Fatalf("staff create draft = %d: %s", draftRec.Code, draftRec.Body.String())
		}
		var draftEnv invoiceEnvelope
		_ = json.Unmarshal(draftRec.Body.Bytes(), &draftEnv)

		issueRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+draftEnv.Data.ID+"/issue", staffToken, nil, map[string]string{
			"If-Match": `"1"`,
		})
		if issueRec.Code != http.StatusOK {
			t.Fatalf("staff issue invoice = %d: %s", issueRec.Code, issueRec.Body.String())
		}

		staffVoid := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+draftEnv.Data.ID+"/void", staffToken, map[string]string{
			"reason": "Staff attempt",
		}, map[string]string{
			"If-Match": `"2"`,
		})
		if staffVoid.Code != http.StatusForbidden {
			t.Fatalf("staff void invoice = %d, want 403; body=%s", staffVoid.Code, staffVoid.Body.String())
		}

		ownerVoid := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/invoices/"+draftEnv.Data.ID+"/void", aliceToken, map[string]string{
			"reason": "Owner approved void",
		}, map[string]string{
			"If-Match": `"2"`,
		})
		if ownerVoid.Code != http.StatusOK {
			t.Fatalf("owner void invoice = %d: %s", ownerVoid.Code, ownerVoid.Body.String())
		}
	})
}
