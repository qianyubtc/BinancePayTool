package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"
)

const (
	fetchFailureThreshold = 3
	backlogThreshold      = time.Minute
	backlogCheckInterval  = 15 * time.Second
)

// 告警只携带定位故障所需的网关内部标识，交易详情与接入凭据留在支付系统内。
type alertEvent struct {
	Type                string `json:"type"`
	Status              string `json:"status"`
	Instance            string `json:"instance"`
	Timestamp           int64  `json:"timestamp"`
	AccountID           string `json:"account_id,omitempty"`
	CallbackID          int64  `json:"callback_id,omitempty"`
	OrderID             string `json:"order_id,omitempty"`
	Event               string `json:"event,omitempty"`
	Attempts            int    `json:"attempts,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
	OverdueSeconds      int64  `json:"overdue_seconds,omitempty"`
}

type alertSink struct {
	instance string
	url      string
	queue    chan []byte
	logger   *log.Logger
}

func newAlerts(cfg *Config) *alertSink {
	a := &alertSink{instance: cfg.Listen, url: cfg.AlertWebhookURL, logger: log.Default()}
	if a.url != "" {
		a.queue = make(chan []byte, 64)
	}
	return a
}

func (a *alertSink) emit(e alertEvent) {
	e.Timestamp, e.Instance = nowMs(), a.instance
	body, err := json.Marshal(e)
	if err != nil {
		a.logger.Printf("[error] 序列化告警失败: %v", err)
		return
	}
	a.logger.Printf("[alert] %s", body)
	if a.queue != nil {
		select {
		case a.queue <- body:
		default:
			a.logger.Printf("[warn] 告警 webhook 队列已满，告警已写入日志 type=%s", e.Type)
		}
	}
}

func (a *alertSink) run(ctx context.Context) {
	if a.queue == nil {
		return
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for {
		select {
		case <-ctx.Done():
			return
		case body := <-a.queue:
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
			if err != nil {
				a.logger.Print("[warn] 无法构造告警 webhook 请求")
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				// 网络错误可能包含带凭据的 webhook URL。
				a.logger.Print("[warn] 告警 webhook 投递失败，告警已写入日志")
				continue
			}
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				a.logger.Printf("[warn] 告警 webhook 返回 HTTP %d，告警已写入日志", resp.StatusCode)
			}
		}
	}
}
