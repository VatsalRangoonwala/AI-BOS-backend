//go:build integration

package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/orders"
)

type orderEnvelope struct {
	Data orders.Order `json:"data"`
}

type orderListEnvelope struct {
	Data struct {
		Orders     []orders.Order `json:"orders"`
		NextCursor *string        `json:"nextCursor"`
	} `json:"data"`
}

func doRequestWithHeaders(
	t *testing.T,
	handler http.Handler,
	method string,
	path string,
	token string,
	body any,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()

	var reqBody *bytes.Reader
	if body != nil {
		jsonBytes, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reqBody = bytes.NewReader(jsonBytes)
	} else {
		reqBody = bytes.NewReader(nil)
	}

	req := httptest.NewRequest(method, path, reqBody)
	n := atomic.AddUint64(&testIPCounter, 1)
	req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", n%250+1)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestOrdersLifecycleAndConcurrency(t *testing.T) {
	handler, db, redisClient, _ := setupTestApp(t)
	defer db.Close()
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			t.Errorf("close Redis client: %v", closeErr)
		}
	}()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	aliceEmail := fmt.Sprintf("alice_ord_%s@example.com", suffix)
	bobEmail := fmt.Sprintf("bob_ord_%s@example.com", suffix)

	// Register Alice & Bob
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

	// Seed Alice Customer & Product (stock = 10, price = 1500.00 INR = 150000 minor)
	custRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/customers", aliceToken, map[string]any{
		"name":  "Rahul Verma",
		"phone": "+919988776655",
	})
	if custRec.Code != http.StatusCreated {
		t.Fatalf("create customer = %d: %s", custRec.Code, custRec.Body.String())
	}
	var custResp customerEnvelope
	_ = json.Unmarshal(custRec.Body.Bytes(), &custResp)
	customerID := custResp.Data.ID

	prodRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/products", aliceToken, map[string]any{
		"name":           "Boat Earphones",
		"sku":            "BOAT-" + suffix,
		"salePriceMinor": 150000,
		"costPriceMinor": 90000,
		"initialStock":   10,
	})
	if prodRec.Code != http.StatusCreated {
		t.Fatalf("create product = %d: %s", prodRec.Code, prodRec.Body.String())
	}
	var prodResp productEnvelope
	_ = json.Unmarshal(prodRec.Body.Bytes(), &prodResp)
	productID := prodResp.Data.ID

	var orderID string

	t.Run("Create Draft Order with Server-Calculated Totals and Idempotency", func(t *testing.T) {
		idemKey := "create-ord-" + suffix
		payload := map[string]any{
			"customerId":    customerID,
			"discountMinor": 10000,
			"notes":         "Hold for pickup",
			"items": []map[string]any{
				{"productId": productID, "quantity": 4, "discountMinor": 5000},
			},
		}
		rec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, payload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create order = %d: %s", rec.Code, rec.Body.String())
		}
		var resp orderEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		// 4 * 150000 - 5000 = 595000 subtotal; - 10000 order discount = 585000 total
		if resp.Data.SubtotalMinor != 595000 || resp.Data.TotalMinor != 585000 {
			t.Fatalf("unexpected server totals: subtotal=%d total=%d", resp.Data.SubtotalMinor, resp.Data.TotalMinor)
		}
		if resp.Data.Status != orders.StatusDraft || resp.Data.PaymentStatus != orders.PaymentStatusUnpaid {
			t.Fatalf("unexpected statuses: %s / %s", resp.Data.Status, resp.Data.PaymentStatus)
		}
		if resp.Data.CustomerName == nil || *resp.Data.CustomerName != "Rahul Verma" {
			t.Fatalf("expected customerName Rahul Verma, got %v", resp.Data.CustomerName)
		}
		orderID = resp.Data.ID

		// Replay same idempotency key returns the exact same order
		replay := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, payload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if replay.Code != http.StatusCreated {
			t.Fatalf("replay create order = %d: %s", replay.Code, replay.Body.String())
		}
		var replayResp orderEnvelope
		_ = json.Unmarshal(replay.Body.Bytes(), &replayResp)
		if replayResp.Data.ID != orderID {
			t.Fatalf("idempotent replay returned different order ID: %s vs %s", replayResp.Data.ID, orderID)
		}

		// Reusing key with modified payload returns 409 idempotency_conflict
		badPayload := map[string]any{
			"customerId":    customerID,
			"discountMinor": 0,
			"items": []map[string]any{
				{"productId": productID, "quantity": 4, "discountMinor": 5000},
			},
		}
		conflict := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, badPayload, map[string]string{
			"Idempotency-Key": idemKey,
		})
		if conflict.Code != http.StatusConflict {
			t.Fatalf("idempotency conflict status = %d, want 409", conflict.Code)
		}
	})

	t.Run("Cross-Tenant Order Isolation", func(t *testing.T) {
		rec1 := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID, bobToken, nil)
		if rec1.Code != http.StatusForbidden {
			t.Fatalf("bob reading alice business order = %d, want 403", rec1.Code)
		}
		rec2 := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+bobBizID+"/orders/"+orderID, bobToken, nil)
		if rec2.Code != http.StatusNotFound {
			t.Fatalf("bob querying alice order under bob biz = %d, want 404", rec2.Code)
		}
		rec3 := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+bobBizID+"/orders", bobToken, map[string]any{
			"customerId": customerID,
			"items":      []map[string]any{{"productId": productID, "quantity": 1}},
		})
		if rec3.Code != http.StatusNotFound {
			t.Fatalf("bob creating order with alice customer/product = %d, want 404", rec3.Code)
		}
	})

	t.Run("Update Draft Order with Optimistic Concurrency", func(t *testing.T) {
		stale := doRequestWithHeaders(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID, aliceToken, map[string]any{
			"notes": "stale update",
		}, map[string]string{"If-Match": `"99"`})
		if stale.Code != http.StatusConflict {
			t.Fatalf("stale If-Match status = %d, want 409", stale.Code)
		}

		okRec := doRequestWithHeaders(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID, aliceToken, map[string]any{
			"status": "pending",
			"notes":  nil,
			"items": []map[string]any{
				{"productId": productID, "quantity": 6},
			},
			"discountMinor": 0,
		}, map[string]string{"If-Match": `"1"`})
		if okRec.Code != http.StatusOK {
			t.Fatalf("update order = %d: %s", okRec.Code, okRec.Body.String())
		}
		var updated orderEnvelope
		_ = json.Unmarshal(okRec.Body.Bytes(), &updated)
		if updated.Data.Status != orders.StatusPending || updated.Data.TotalMinor != 900000 || updated.Data.Notes != nil || updated.Data.Version != 2 {
			t.Fatalf("unexpected updated order: %+v", updated.Data)
		}
	})

	t.Run("Confirm Reserves Stock, Retry Safe, Complete Deducts Stock and Appends Movement", func(t *testing.T) {
		confirmKey := "confirm-ord-" + suffix
		confirmRec := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/confirm", aliceToken, nil, map[string]string{
			"Idempotency-Key": confirmKey,
			"If-Match":        `"2"`,
		})
		if confirmRec.Code != http.StatusOK {
			t.Fatalf("confirm order = %d: %s", confirmRec.Code, confirmRec.Body.String())
		}

		// Retry confirm with same Idempotency-Key succeeds despite status now being confirmed
		retryConfirm := doRequestWithHeaders(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/confirm", aliceToken, nil, map[string]string{
			"Idempotency-Key": confirmKey,
			"If-Match":        `"2"`,
		})
		if retryConfirm.Code != http.StatusOK {
			t.Fatalf("retry confirm = %d: %s", retryConfirm.Code, retryConfirm.Body.String())
		}

		// Verify product balance: onHand=10, reserved=6
		prodGet := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pCheck productEnvelope
		_ = json.Unmarshal(prodGet.Body.Bytes(), &pCheck)
		if pCheck.Data.OnHand != 10 || pCheck.Data.Reserved != 6 {
			t.Fatalf("after confirm expected onHand=10 reserved=6, got onHand=%d reserved=%d", pCheck.Data.OnHand, pCheck.Data.Reserved)
		}

		// Editing confirmed order via PATCH must fail with 409
		editConfirmed := doRequest(t, handler, http.MethodPatch, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID, aliceToken, map[string]any{
			"notes": "cannot edit",
		})
		if editConfirmed.Code != http.StatusConflict {
			t.Fatalf("editing confirmed order = %d, want 409", editConfirmed.Code)
		}

		// Process and Complete
		procRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/process", aliceToken, nil)
		if procRec.Code != http.StatusOK {
			t.Fatalf("process order = %d: %s", procRec.Code, procRec.Body.String())
		}

		compRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/complete", aliceToken, nil)
		if compRec.Code != http.StatusOK {
			t.Fatalf("complete order = %d: %s", compRec.Code, compRec.Body.String())
		}

		// Verify balance deducted: onHand=4, reserved=0
		prodAfter := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pAfter productEnvelope
		_ = json.Unmarshal(prodAfter.Body.Bytes(), &pAfter)
		if pAfter.Data.OnHand != 4 || pAfter.Data.Reserved != 0 {
			t.Fatalf("after complete expected onHand=4 reserved=0, got onHand=%d reserved=%d", pAfter.Data.OnHand, pAfter.Data.Reserved)
		}

		// Verify sale stock movement linked to order
		moveRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID+"/movements", aliceToken, nil)
		var moveResp stockMovementsListEnvelope
		_ = json.Unmarshal(moveRec.Body.Bytes(), &moveResp)
		if len(moveResp.Data.Movements) != 2 || moveResp.Data.Movements[0].MovementType != "sale" || moveResp.Data.Movements[0].Quantity != -6 {
			t.Fatalf("unexpected stock movements after completion: %+v", moveResp.Data.Movements)
		}

		// Cannot cancel a completed order
		cancelCompleted := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+orderID+"/cancel", aliceToken, nil)
		if cancelCompleted.Code != http.StatusConflict {
			t.Fatalf("cancel completed order = %d, want 409", cancelCompleted.Code)
		}
	})

	t.Run("Concurrent Confirmation Prevents Overselling and Cancel Releases Reservation", func(t *testing.T) {
		// Remaining onHand is 4. Create two draft orders each requesting 3 units.
		createOrder := func() string {
			rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders", aliceToken, map[string]any{
				"customerId": customerID,
				"items":      []map[string]any{{"productId": productID, "quantity": 3}},
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("create competing order = %d: %s", rec.Code, rec.Body.String())
			}
			var o orderEnvelope
			_ = json.Unmarshal(rec.Body.Bytes(), &o)
			return o.Data.ID
		}
		o1 := createOrder()
		o2 := createOrder()

		var wg sync.WaitGroup
		codes := make([]int, 2)
		for idx, id := range []string{o1, o2} {
			wg.Add(1)
			go func(i int, targetID string) {
				defer wg.Done()
				rec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+targetID+"/confirm", aliceToken, nil)
				codes[i] = rec.Code
			}(idx, id)
		}
		wg.Wait()

		okCount := 0
		conflictCount := 0
		var winnerID string
		for idx, code := range codes {
			switch code {
			case http.StatusOK:
				okCount++
				if idx == 0 {
					winnerID = o1
				} else {
					winnerID = o2
				}
			case http.StatusConflict:
				conflictCount++
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("expected 1 confirm success and 1 conflict, got codes=%v", codes)
		}

		// Cancel winner -> reserved must drop back to 0
		cancelRec := doRequest(t, handler, http.MethodPost, "/api/v1/businesses/"+aliceBizID+"/orders/"+winnerID+"/cancel", aliceToken, map[string]any{
			"reason": "Customer requested cancellation",
		})
		if cancelRec.Code != http.StatusOK {
			t.Fatalf("cancel confirmed order = %d: %s", cancelRec.Code, cancelRec.Body.String())
		}

		prodCheck := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/products/"+productID, aliceToken, nil)
		var pCheck productEnvelope
		_ = json.Unmarshal(prodCheck.Body.Bytes(), &pCheck)
		if pCheck.Data.OnHand != 4 || pCheck.Data.Reserved != 0 {
			t.Fatalf("after cancel expected onHand=4 reserved=0, got onHand=%d reserved=%d", pCheck.Data.OnHand, pCheck.Data.Reserved)
		}

		// List & filter orders
		listRec := doRequest(t, handler, http.MethodGet, "/api/v1/businesses/"+aliceBizID+"/orders?status=completed", aliceToken, nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("list orders = %d: %s", listRec.Code, listRec.Body.String())
		}
		var listResp orderListEnvelope
		_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
		if len(listResp.Data.Orders) != 1 || listResp.Data.Orders[0].ID != orderID || len(listResp.Data.Orders[0].Items) != 1 {
			t.Fatalf("unexpected listed completed orders: %+v", listResp.Data.Orders)
		}
	})
}
