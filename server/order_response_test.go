package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

func TestDynamicAccountReadFailure(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	st := e.app.st
	acc := &Account{APIKey: "merchant-key", APISecret: "test", UID: "90000002", ReceiveLink: "https://merchant.test/pay", ReceiveEmail: "pay@merchant.test"}
	if err := st.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	// Fail the response lookup after the account passed validation and the order was inserted.
	if _, err := st.db.Exec(`CREATE TRIGGER unreadable_account AFTER INSERT ON orders
		WHEN NEW.merchant_order_id='M-read-failure'
		BEGIN UPDATE accounts SET api_secret='unreadable' WHERE id=NEW.account_id; END`); err != nil {
		t.Fatal(err)
	}
	assertUnavailable := func(method, path string, body []byte) {
		t.Helper()
		status, out := e.doSigned(method, path, body)
		if status != http.StatusServiceUnavailable || out["code"] != "ERR_INTERNAL" || out["data"] != nil {
			t.Fatalf("%s %s: expected retryable error without payment details, got %d %v", method, path, status, out)
		}
	}
	body, _ := json.Marshal(createReq{AccountID: acc.ID, MerchantOrderID: "M-read-failure", Currency: "USDT", Amount: "3"})
	assertUnavailable("POST", "/api/v1/orders", body)
	o, err := st.OrderByMerchantID("M-read-failure")
	if err != nil {
		t.Fatal(err)
	}
	byID := "/api/v1/orders/" + o.ID
	byMerchant := "/api/v1/orders/by-merchant/" + o.MerchantOrderID
	assertUnavailable("GET", byID, nil)
	assertUnavailable("GET", byMerchant, nil)
	other, _ := json.Marshal(createReq{AccountID: acc.ID, MerchantOrderID: "M-before-insert", Currency: "USDT", Amount: "3"})
	assertUnavailable("POST", "/api/v1/orders", other)
	if _, err := st.OrderByMerchantID("M-before-insert"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("order created with unreadable account: %v", err)
	}
	if d := e.create("M-default", "USDT", "3", ""); d["receive_uid"] != e.app.cfg.BinanceUID {
		t.Fatalf("unrelated default account: %v", d)
	}
	if err := st.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{byID, byMerchant} {
		status, out := e.doSigned("GET", path, nil)
		d, _ := out["data"].(map[string]any)
		if status != 200 || d["order_id"] != o.ID || d["status"] != "pending" || d["pay_amount"] != fmtAmount(o.PayAmount) ||
			d["receive_uid"] != acc.UID || d["receive_link"] != acc.ReceiveLink || d["receive_email"] != acc.ReceiveEmail {
			t.Fatalf("recovered order: %d %v", status, out)
		}
	}
	if status, out := e.doSigned("POST", "/api/v1/orders", body); status != 409 || out["code"] != "ERR_DUPLICATE" {
		t.Fatalf("duplicate order after recovery: %d %v", status, out)
	}
	// Closing can commit before its response is rendered, just like creation.
	if _, err := st.db.Exec(`UPDATE accounts SET api_secret='unreadable' WHERE id=?`, acc.ID); err != nil {
		t.Fatal(err)
	}
	assertUnavailable("POST", byID+"/close", nil)
	if err := st.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	status, out := e.doSigned("GET", byMerchant, nil)
	closed, _ := out["data"].(map[string]any)
	if status != 200 || closed["status"] != "closed" || closed["receive_uid"] != acc.UID {
		t.Fatalf("closed order after recovery: %d %v", status, out)
	}
}
