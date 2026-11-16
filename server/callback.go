package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"
)

var cbSchedule = []int64{0, 15, 60, 300, 900, 3600, 10800} // 秒

type Notifier struct {
	cfg        *Config
	st         *Store
	hc         *http.Client
	alerts     *alertSink
	backlogged bool // 仅由独立的积压监控协程更新
}

func newNotifier(cfg *Config, st *Store, alerts *alertSink) *Notifier {
	return &Notifier{cfg: cfg, st: st, alerts: alerts, hc: &http.Client{Timeout: 10 * time.Second}}
}

func (n *Notifier) monitorBacklog(ctx context.Context) {
	ticker := time.NewTicker(backlogCheckInterval)
	defer ticker.Stop()
	for {
		n.checkBacklog(ctx, nowMs())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (n *Notifier) checkBacklog(ctx context.Context, now int64) {
	delay, err := n.st.OldestCallbackDelay(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[error] 检查回调积压失败: %v", err)
		}
		return
	}
	backlogged := delay >= backlogThreshold.Milliseconds()
	if n.backlogged == backlogged {
		return
	}
	n.backlogged = backlogged
	status := "resolved"
	if backlogged {
		status = "firing"
	}
	n.alerts.emit(alertEvent{Type: "callback_backlog", Status: status, OverdueSeconds: delay / 1000})
}

func (n *Notifier) run(ctx context.Context) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			jobs, err := n.st.DueCallbacks(10)
			if err != nil {
				log.Printf("[error] 读取回调队列失败: %v", err)
				continue
			}
			for _, j := range jobs {
				n.deliver(j)
			}
		}
	}
}

type callbackMessage struct {
	Event           string `json:"event"`
	OrderID         string `json:"order_id"`
	AccountID       string `json:"account_id"`
	MerchantOrderID string `json:"merchant_order_id"`
	Status          string `json:"status"`
	Currency        string `json:"currency"`
	BaseAmount      string `json:"base_amount"`
	PayAmount       string `json:"pay_amount"`
	ActualAmount    string `json:"actual_amount"`
	Overpaid        bool   `json:"overpaid"`
	MatchedBy       string `json:"matched_by"`
	BinanceOrderID  string `json:"binance_order_id"`
	BinanceTxnID    string `json:"binance_txn_id"`
	PayerID         string `json:"payer_id"`
	PayerBinanceID  string `json:"payer_binance_id"`
	CounterpartyID  string `json:"counterparty_id"`
	PaidAt          int64  `json:"paid_at"`
	Timestamp       int64  `json:"timestamp,omitempty"` // 本次投递时间，入队时留空
}

func callbackFor(o *Order, event string) callbackMessage {
	p := callbackMessage{
		Event: event, Status: event, OrderID: o.ID, AccountID: o.AccountID,
		MerchantOrderID: o.MerchantOrderID, Currency: o.Currency,
		BaseAmount: fmtAmount(o.BaseAmount), PayAmount: fmtAmount(o.PayAmount),
	}
	// 旧版队列只记录了事件类型；即使订单后来已支付，过期时也没有实收或付款人信息。
	if event == "expired" {
		return p
	}
	if o.ActualAmount > 0 {
		p.ActualAmount = fmtAmount(o.ActualAmount)
	}
	p.Overpaid, p.MatchedBy, p.PaidAt = o.Overpaid, o.MatchedBy, o.PaidAt
	p.BinanceOrderID, p.BinanceTxnID = o.BinanceOrderID, o.BinanceTxnID
	p.PayerID, p.PayerBinanceID, p.CounterpartyID = o.PayerID, o.PayerBinanceID, o.CounterpartyID
	return p
}

func (n *Notifier) message(j cbJob) (callbackMessage, error) {
	if j.Payload != nil {
		var p callbackMessage
		err := json.Unmarshal(j.Payload, &p)
		return p, err
	}
	// 升级前的 paid 和 underpaid 均为终态，可从订单恢复其付款字段。
	o, err := n.st.OrderByID(j.OrderID)
	if err != nil {
		return callbackMessage{}, err
	}
	if j.Event != "expired" && j.Event != o.Status {
		return callbackMessage{}, fmt.Errorf("回调事件 %s 与订单状态 %s 不符", j.Event, o.Status)
	}
	return callbackFor(o, j.Event), nil
}

func (n *Notifier) deliver(j cbJob) {
	if j.CallbackURL == "" {
		if err := n.st.CallbackDone(j.ID); err != nil {
			log.Printf("[error] 更新空回调任务失败 id=%d: %v", j.ID, err)
		}
		return
	}
	p, err := n.message(j)
	if err != nil {
		n.retry(j, err.Error())
		return
	}
	p.Timestamp = nowMs()
	body, err := json.Marshal(p)
	if err != nil {
		n.retry(j, err.Error())
		return
	}
	ts := strconv.FormatInt(p.Timestamp, 10)
	nonce := newNonce()
	req, err := http.NewRequest("POST", j.CallbackURL, bytes.NewReader(body))
	if err != nil {
		n.retry(j, fmt.Sprintf("bad url: %v", err))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-BPG-Timestamp", ts)
	req.Header.Set("X-BPG-Nonce", nonce)
	req.Header.Set("X-BPG-Signature", signCallback(n.cfg.APIAuthKey, ts, nonce, body))
	resp, err := n.hc.Do(req)
	if err != nil {
		n.retry(j, err.Error())
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := n.st.CallbackDone(j.ID); err != nil {
			log.Printf("[error] 保存回调成功状态失败 id=%d: %v", j.ID, err)
			return
		}
		log.Printf("[info] 回调成功 order=%s event=%s → %s", j.OrderID, j.Event, j.CallbackURL)
		return
	}
	n.retry(j, fmt.Sprintf("HTTP %d", resp.StatusCode))
}

func (n *Notifier) retry(j cbJob, errStr string) {
	next := j.Attempt + 1
	giveUp := next >= len(cbSchedule)
	var nextAt int64
	if !giveUp {
		nextAt = nowMs() + cbSchedule[next]*1000
	}
	updated, err := n.st.CallbackRetry(j.ID, next, nextAt, errStr, giveUp)
	if err != nil {
		log.Printf("[error] 保存回调重试状态失败 id=%d: %v", j.ID, err)
		return
	}
	if !updated {
		return
	}
	if giveUp {
		n.alerts.emit(alertEvent{Type: "callback_retries_exhausted", Status: "firing", CallbackID: j.ID, OrderID: j.OrderID, Event: j.Event, Attempts: next})
		return
	}
	log.Printf("[warn] 回调失败将重试 order=%s attempt=%d err=%s", j.OrderID, next, errStr)
}
