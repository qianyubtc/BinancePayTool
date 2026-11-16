package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// query_only makes SQLite return a real write error while the normal order and
// transaction lookups still succeed. The test DB uses a single connection.
func TestSettlementWriteFailureIsRetryable(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	st, matcher := e.app.st, e.app.matcher
	o := securityOrder(t, e, "write-error", "10")
	other := securityOrder(t, e, "other-order", "20")
	txn := mkTxn(nextBinanceOrderID(), fmtAmount(o.PayAmount), "USDT", "")
	e.mock.inject(txn)

	if _, err := st.db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	if err := matcher.applyTxn(matcher.stateFor(o.AccountID), txn); err == nil {
		t.Fatal("poller swallowed a database write error")
	}
	body, _ := json.Marshal(map[string]string{"binance_order_id": txn.OrderID})
	resp, err := http.Post(e.srv.URL+"/pay/"+o.Token+"/claim", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var failure struct{ Code, Message string }
	if err := json.NewDecoder(resp.Body).Decode(&failure); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 503 || failure.Code != "ERR_INTERNAL" || !strings.Contains(failure.Message, "稍后重试") {
		t.Fatalf("write failure reported incorrectly: %d %+v", resp.StatusCode, failure)
	}
	assertUnchangedPayment(t, e, o, txn)
	if _, err := st.db.Exec("PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	if got := claimHTTP(t, e, o, txn, true); got.Code != "OK" || got.Status != "paid" {
		t.Fatalf("retry after recovery: %+v", got)
	}
	// Exercise the insert conflict itself as well as the public duplicate check.
	ok, err := st.Finish(other, "paid", "claim", txn.OrderID, txn.TransactionID, "", "", "", "", other.PayAmount, 60)
	if err != nil || ok {
		t.Fatalf("actual consumed ID: %v %v", ok, err)
	}
	if got := claimHTTP(t, e, other, txn, true); got.Code != "CONSUMED" || got.Status != "pending" {
		t.Fatalf("another order claimed the same payment: %+v", got)
	}
	// Another order state change must roll back an unused ID as well.
	second := nextBinanceOrderID()
	ok, err = st.Finish(o, "paid", "claim", second, "", "", "", "", "", o.PayAmount, 60)
	if ok || !errors.Is(err, ErrState) {
		t.Fatalf("terminal order: %v %v", ok, err)
	}
	consumed, err := st.Consumed(second)
	if err != nil || consumed {
		t.Fatalf("unused ID after rollback: %v %v", consumed, err)
	}
	jobs, err := st.DueCallbacks(10)
	if err != nil || len(jobs) != 1 || jobs[0].OrderID != o.ID || jobs[0].Event != "paid" {
		t.Fatalf("expected one paid callback: %+v %v", jobs, err)
	}
}
