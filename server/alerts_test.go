package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Read the actual journal output. The default configuration has no webhook.
func captureAlerts(e *env) *bytes.Buffer {
	var b bytes.Buffer
	e.app.alerts.logger = log.New(&b, "", 0)
	return &b
}

func takeAlerts(t *testing.T, b *bytes.Buffer, want int) []alertEvent {
	t.Helper()
	var events []alertEvent
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if line == "" {
			continue
		}
		body, ok := strings.CutPrefix(line, "[alert] ")
		var event alertEvent
		if !ok || json.Unmarshal([]byte(body), &event) != nil || event.Timestamp <= 0 || event.Instance == "" {
			t.Fatalf("invalid alert: %s", line)
		}
		events = append(events, event)
	}
	b.Reset()
	if len(events) != want {
		t.Fatalf("expected %d alerts, got %+v", want, events)
	}
	return events
}

func TestHistoryFetchAlertsByAccount(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	m, st := e.app.matcher, e.app.st
	output := captureAlerts(e)
	def := m.stateFor(defaultAccountID)
	def.bc.key = "bad"
	if polled, err := m.scan(def); polled || err != nil {
		t.Fatalf("idle scan: %v %v", polled, err)
	}
	o := securityOrder(t, e, "fetch-default", "8")
	acc := &Account{APIKey: "sub-key", APISecret: "test", UID: "90000002"}
	if err := st.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOrder(e.app.cfg, acc.ID, "fetch-sub", "USDT", o.BaseAmount, 900, "", ""); err != nil {
		t.Fatal(err)
	}
	sub := m.stateFor(acc.ID)
	sub.bc.key = "bad"
	failScan := func(as *accountState) {
		t.Helper()
		if polled, err := m.scan(as); !polled || err == nil {
			t.Fatalf("expected failed upstream scan: %v %v", polled, err)
		}
	}
	for i := 0; i < 2; i++ {
		failScan(def)
		failScan(sub)
	}
	takeAlerts(t, output, 0)
	if _, err := m.Claim(o, nextBinanceOrderID()); err == nil {
		t.Fatal("expected claim history fetch to fail")
	}
	event := takeAlerts(t, output, 1)[0]
	if event.Type != "payment_history_fetch_failed" || event.Status != "firing" || event.AccountID != defaultAccountID || event.ConsecutiveFailures != 3 {
		t.Fatalf("bad history alert: %+v", event)
	}
	failScan(def)
	takeAlerts(t, output, 0)
	// A successful empty response resets a below-threshold streak independently.
	sub.bc.key = acc.APIKey
	if _, err := m.scan(sub); err != nil {
		t.Fatal(err)
	}
	sub.bc.key = "bad"
	failScan(sub)
	takeAlerts(t, output, 0)
	def.bc.key = "k"
	if _, err := m.scan(def); err != nil {
		t.Fatal(err)
	}
	event = takeAlerts(t, output, 1)[0]
	if event.Status != "resolved" || event.AccountID != defaultAccountID {
		t.Fatalf("bad history recovery: %+v", event)
	}
	failScan(sub)
	failScan(sub)
	event = takeAlerts(t, output, 1)[0]
	if event.Status != "firing" || event.AccountID != acc.ID {
		t.Fatalf("bad dynamic account alert: %+v", event)
	}
}

func TestCallbackBacklogAlerts(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	output := captureAlerts(e)
	n, st := e.app.notifier, e.app.st
	o := securityOrder(t, e, "backlog", "2")
	empty := e.create("no-callback", "USDT", "4", "")["order_id"].(string)
	now := nowMs()
	insert := func(order string, due int64, done, attempt int) int64 {
		t.Helper()
		r, err := st.db.Exec("INSERT INTO callbacks(order_id,event,next_at,done,attempt) VALUES(?, 'paid', ?, ?, ?)", order, due, done, attempt)
		if err != nil {
			t.Fatal(err)
		}
		id, err := r.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert(empty, now-86400000, 0, 0)
	insert(o.ID, now-86400000, 1, 7)
	insert(o.ID, now+86400000, 0, 4)
	id := insert(o.ID, now, 0, 0)
	check := func(when int64) { n.checkBacklog(context.Background(), when) }
	check(now + backlogThreshold.Milliseconds() - 1)
	takeAlerts(t, output, 0)
	check(now + backlogThreshold.Milliseconds())
	event := takeAlerts(t, output, 1)[0]
	if event.Type != "callback_backlog" || event.Status != "firing" || event.OverdueSeconds != 60 {
		t.Fatalf("bad backlog alert: %+v", event)
	}
	check(now + 90000)
	takeAlerts(t, output, 0)
	if err := st.CallbackDone(id); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	n.checkBacklog(cancelled, now+90000)
	takeAlerts(t, output, 0) // Failed observations cannot resolve an incident.
	check(now + 90000)
	event = takeAlerts(t, output, 1)[0]
	if event.Status != "resolved" || event.Type != "callback_backlog" {
		t.Fatalf("bad backlog recovery: %+v", event)
	}
	check(now + 95000)
	takeAlerts(t, output, 0)
}

func TestCallbackExhaustionAlertAfterCommit(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	output := captureAlerts(e)
	merchant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer merchant.Close()
	d := e.create("exhaustion", "USDT", "3", merchant.URL+"/private-callback")
	id := d["order_id"].(string)
	txn := mkTxn(nextBinanceOrderID(), d["pay_amount"].(string), "USDT", "")
	if err := e.app.matcher.applyTxn(e.app.matcher.stateFor(defaultAccountID), txn); err != nil {
		t.Fatal(err)
	}
	st, n := e.app.st, e.app.notifier
	for attempt := range len(cbSchedule) {
		if _, err := st.db.Exec("UPDATE callbacks SET next_at=0 WHERE order_id=?", id); err != nil {
			t.Fatal(err)
		}
		jobs, err := st.DueCallbacks(2)
		if err != nil || len(jobs) != 1 || jobs[0].Attempt != attempt {
			t.Fatalf("retry #%d: %+v %v", attempt, jobs, err)
		}
		job := jobs[0]
		if attempt < len(cbSchedule)-1 {
			n.deliver(job)
			takeAlerts(t, output, 0)
			continue
		}
		if _, err := st.db.Exec("PRAGMA query_only=ON"); err != nil {
			t.Fatal(err)
		}
		n.deliver(job)
		takeAlerts(t, output, 0)
		if _, err := st.db.Exec("PRAGMA query_only=OFF"); err != nil {
			t.Fatal(err)
		}
		n.deliver(job)
		event := takeAlerts(t, output, 1)[0]
		if event.Type != "callback_retries_exhausted" || event.Status != "firing" || event.CallbackID != job.ID || event.OrderID != id || event.Event != "paid" || event.Attempts != len(cbSchedule) {
			t.Fatalf("bad exhaustion alert: %+v", event)
		}
		n.retry(job, "stale failure")
		takeAlerts(t, output, 0)
	}
	var done, attempts int
	var reason string
	if err := st.db.QueryRow("SELECT done,attempt,last_err FROM callbacks WHERE order_id=?", id).Scan(&done, &attempts, &reason); err != nil || done != 1 || attempts != len(cbSchedule) || reason != "GIVE_UP: HTTP 503" {
		t.Fatalf("exhaustion persistence: %d %d %q %v", done, attempts, reason, err)
	}
	o, err := st.OrderByID(id)
	if err != nil || o.Status != "paid" {
		t.Fatalf("order status after exhaustion: %+v %v", o, err)
	}
}

func TestAlertWebhookIndependentOfPayment(t *testing.T) {
	e := newEnvWithWorkers(t, false)
	received := make(chan []byte, 1)
	release := make(chan struct{})
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || err != nil {
			t.Errorf("invalid webhook request: %s %v", r.Method, err)
		}
		received <- body
		<-release
		w.WriteHeader(503)
	}))
	defer sink.Close()
	e.app.cfg.AlertWebhookURL = sink.URL + "/test-hook-token"
	a := newAlerts(e.app.cfg)
	var output bytes.Buffer
	a.logger = log.New(&output, "", 0)
	e.app.matcher.alerts = a
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.run(ctx) }()
	unblock := sync.OnceFunc(func() { close(release) })
	defer func() { unblock(); cancel(); <-done }()
	o := securityOrder(t, e, "slow-alert-receiver", "5")
	as := e.app.matcher.stateFor(defaultAccountID)
	as.bc.key = "bad"
	for range fetchFailureThreshold {
		if _, err := e.app.matcher.scan(as); err == nil {
			t.Fatal("expected fetch failure")
		}
	}
	select {
	case body := <-received:
		var event alertEvent
		if err := json.Unmarshal(body, &event); err != nil || event.Type != "payment_history_fetch_failed" || event.Status != "firing" || bytes.Contains(body, []byte("test-hook-token")) {
			t.Fatalf("bad webhook body: %s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no webhook received")
	}
	// The receiver still holds the first request open while the gateway confirms payment.
	as.bc.key = "k"
	e.mock.inject(mkTxn(nextBinanceOrderID(), fmtAmount(o.PayAmount), "USDT", ""))
	if _, err := e.app.matcher.scan(as); err != nil {
		t.Fatal(err)
	}
	got, err := e.app.st.OrderByID(o.ID)
	if err != nil || got.Status != "paid" {
		t.Fatalf("payment while alert pending: %+v %v", got, err)
	}
	unblock()
	select {
	case body := <-received:
		var event alertEvent
		if err := json.Unmarshal(body, &event); err != nil || event.Status != "resolved" {
			t.Fatalf("expected recovery after webhook failure: %s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed webhook blocked subsequent alert")
	}
	cancel()
	<-done
	if !strings.Contains(output.String(), "HTTP 503") || strings.Contains(output.String(), "test-hook-token") {
		t.Fatalf("unexpected webhook failure log: %s", output.String())
	}
}
