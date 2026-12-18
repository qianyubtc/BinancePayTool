package main

import (
	"encoding/json"
	"testing"
)

func TestUSDTAndUSDCEquivalentAutoMatch(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	o := securityOrder(t, e, "usdt-paid-in-usdc", "5")
	txn := mkTxn(nextBinanceOrderID(), fmtAmount(o.PayAmount), "USDC", "")
	as := e.app.matcher.stateFor(o.AccountID)
	if err := e.app.matcher.applyTxn(as, txn); err != nil {
		t.Fatal(err)
	}
	paid, err := e.app.st.OrderByID(o.ID)
	if err != nil {
		t.Fatal(err)
	}
	if paid.Status != "paid" || paid.Currency != "USDC" || paid.BinanceOrderID != txn.OrderID {
		t.Fatalf("expected USDC payment to settle USDT order, got %+v", paid)
	}
	jobs, err := e.app.st.DueCallbacks(10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("expected 1 callback job, got %v, %v", jobs, err)
	}
	var payload callbackMessage
	if err := json.Unmarshal(jobs[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Currency != "USDC" || payload.Event != "paid" {
		t.Fatalf("expected callback currency USDC, got %+v", payload)
	}
}

func TestUSDTAndUSDCEquivalentClaim(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	o := securityOrder(t, e, "usdt-claim-usdc", "99")
	txn := mkTxn(nextBinanceOrderID(), fmtAmount(o.PayAmount), "USDC", "")
	got := claimHTTP(t, e, o, txn, false)
	if got.Code != "OK" || got.Status != "paid" {
		t.Fatalf("expected USDC claim to succeed, got %+v", got)
	}
	paid, _ := e.app.st.OrderByID(o.ID)
	if paid.Currency != "USDC" || paid.MatchedBy != "claim" {
		t.Fatalf("unexpected claimed order: %+v", paid)
	}
}

func TestNonStableCurrencyStillRejected(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	o := securityOrder(t, e, "usdt-reject-bnb", "5")
	txn := mkTxn(nextBinanceOrderID(), fmtAmount(o.PayAmount), "BNB", "")
	got := claimHTTP(t, e, o, txn, false)
	if got.Code != "CURRENCY" || got.Status != "pending" {
		t.Fatalf("expected BNB to be rejected with CURRENCY, got %+v", got)
	}
	if err := e.app.matcher.applyTxn(e.app.matcher.stateFor(o.AccountID), txn); err != nil {
		t.Fatal(err)
	}
	assertUnchangedPayment(t, e, o, txn)
}

func TestEquivalentCurrenciesDoNotCollidePayAmount(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	e.app.cfg.AmountDecimals = 2
	seen := map[int64]bool{}
	for i := 0; i < 40; i++ {
		cur := "USDT"
		if i%2 == 1 {
			cur = "USDC"
		}
		d := e.create("equiv-alloc-"+strconv64(int64(i+1)), cur, "5", "")
		o, err := e.app.st.OrderByID(d["order_id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if seen[o.PayAmount] {
			t.Fatalf("duplicate pay_amount %d allocated across USDT/USDC", o.PayAmount)
		}
		seen[o.PayAmount] = true
	}
}
