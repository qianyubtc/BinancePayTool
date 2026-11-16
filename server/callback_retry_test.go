package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"
)

func TestExpiredCallbackRetryAfterPayment(t *testing.T) {
	for _, queue := range []string{"current", "legacy"} {
		t.Run(queue, func(t *testing.T) {
			e := newEnvWithWorkers(t, false)
			st := e.app.st
			received := make(chan cbRecv, 1)
			replies := make(chan int, 1)
			merchant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				received <- cbRecv{body: body, headers: r.Header.Clone()}
				w.WriteHeader(<-replies)
			}))
			defer merchant.Close()
			d := e.create("M-retry", "USDT", "20", merchant.URL)
			id := d["order_id"].(string)
			if _, err := st.db.Exec(`UPDATE orders SET expires_at=? WHERE id=?`, nowMs()-1000, id); err != nil {
				t.Fatal(err)
			}
			if n, err := st.ExpireDue(e.app.cfg.SuffixCooldown); err != nil || n != 1 {
				t.Fatalf("expire: %d %v", n, err)
			}
			// Advance the queue explicitly so the test exercises the real retry path without sleeping.
			nonces := map[string]bool{}
			deliver := func(n *Notifier, event string, attempt, reply int) map[string]any {
				t.Helper()
				jobs, err := n.st.DueCallbacks(10)
				if err != nil || len(jobs) != 1 || jobs[0].Event != event || jobs[0].Attempt != attempt {
					t.Fatalf("expected %s attempt %d: jobs=%v err=%v", event, attempt, jobs, err)
				}
				replies <- reply
				started := nowMs()
				n.deliver(jobs[0])
				var cb cbRecv
				select {
				case cb = <-received:
				case <-time.After(time.Second):
					t.Fatal("merchant received no callback")
				}
				ts, nonce := cb.headers.Get("X-BPG-Timestamp"), cb.headers.Get("X-BPG-Nonce")
				if nonce == "" || nonces[nonce] || signCallback(testSecret, ts, nonce, cb.body) != cb.headers.Get("X-BPG-Signature") {
					t.Fatal("invalid or reused callback credentials")
				}
				nonces[nonce] = true
				var p map[string]any
				if err := json.Unmarshal(cb.body, &p); err != nil {
					t.Fatal(err)
				}
				headerTS, err := strconv.ParseInt(ts, 10, 64)
				bodyTS, ok := p["timestamp"].(float64)
				if err != nil || headerTS < started || headerTS > nowMs() || !ok || int64(bodyTS) < started || int64(bodyTS) > nowMs() {
					t.Fatalf("invalid delivery timestamp: %s %v", ts, p["timestamp"])
				}
				delete(p, "timestamp")
				if p["event"] != event || p["status"] != event || p["order_id"] != id {
					t.Fatalf("inconsistent %s callback: %v", event, p)
				}
				return p
			}
			expired := deliver(e.app.notifier, "expired", 0, http.StatusServiceUnavailable)
			for _, field := range []string{"actual_amount", "binance_order_id", "binance_txn_id", "matched_by", "payer_id", "payer_binance_id", "counterparty_id"} {
				if expired[field] != "" {
					t.Fatalf("expired callback contains settlement data: %v", expired)
				}
			}
			if expired["paid_at"] != float64(0) || expired["overpaid"] != false {
				t.Fatalf("invalid expired settlement: %v", expired)
			}
			txn := mkTxn(nextBinanceOrderID(), d["pay_amount"].(string), "USDT", "")
			txn.PayerInfo.BinanceID = 1234
			e.mock.inject(txn)
			if _, err := e.app.matcher.scan(e.app.matcher.stateFor(defaultAccountID)); err != nil {
				t.Fatal(err)
			}
			var snapshots int
			if err := st.db.QueryRow(`SELECT count(payload) FROM callbacks WHERE order_id=?`, id).Scan(&snapshots); err != nil || snapshots != 2 {
				t.Fatalf("expected two persisted event snapshots, got %d: %v", snapshots, err)
			}
			if queue == "legacy" {
				// Before the migration, queued jobs only held the order ID, event and retry metadata.
				if _, err := st.db.Exec(`ALTER TABLE callbacks DROP COLUMN payload`); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openStore(e.app.cfg.DBPath)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			notifier := newNotifier(e.app.cfg, reopened, e.app.alerts)
			paid := deliver(notifier, "paid", 0, http.StatusNoContent)
			paidAt, _ := paid["paid_at"].(float64)
			if paid["actual_amount"] != txn.Amount || paid["binance_order_id"] != txn.OrderID || paid["binance_txn_id"] != txn.TransactionID ||
				paid["matched_by"] != "amount" || paid["payer_binance_id"] != "1234" || paidAt <= 0 {
				t.Fatalf("missing settlement on paid callback: %v", paid)
			}
			if _, err := reopened.db.Exec(`UPDATE callbacks SET next_at=0 WHERE order_id=? AND event='expired'`, id); err != nil {
				t.Fatal(err)
			}
			if retry := deliver(notifier, "expired", 1, http.StatusNoContent); !reflect.DeepEqual(retry, expired) {
				t.Fatalf("expired retry changed: first=%v retry=%v", expired, retry)
			}
			rows, err := reopened.DueCallbacks(10)
			if err != nil || len(rows) != 0 {
				t.Fatalf("queue after acknowledgement: %v %v", rows, err)
			}
			o, err := reopened.OrderByID(id)
			if err != nil || o.Status != "paid" || o.BinanceOrderID != txn.OrderID {
				t.Fatalf("final order: %+v %v", o, err)
			}
		})
	}
}
