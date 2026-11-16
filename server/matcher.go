package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultAccountID = "default"

var errFetchHistory = errors.New("查询币安流水失败")

// defaultAccount 把 config.env 里的收款账号包装成 Account，与动态账号统一处理。
func defaultAccount(cfg *Config) *Account {
	return &Account{ID: defaultAccountID, Label: "default", APIKey: cfg.BinanceKey, APISecret: cfg.BinanceSecret, UID: cfg.BinanceUID,
		ReceiveLink: cfg.ReceiveLink, ReceiveEmail: cfg.ReceiveEmail, Status: "active"}
}

// accountState 一个收款账号的轮询状态：币安客户端 + 最近一次拉到的流水缓存。
type accountState struct {
	acc         *Account
	bc          *binanceClient
	cache       []payTxn
	cacheAt     int64
	lastOKWrite int64
	lastErr     string
}

// Matcher 按收款账号轮询币安流水并按三条规则核销该账号的订单：
// ① 唯一金额精确匹配 ② 备注含 note_code ③ 收银页回填币安订单编号（claim）。
// 不同账号的流水与订单严格隔离。
type Matcher struct {
	cfg           *Config
	st            *Store
	mu            sync.Mutex
	accs          map[string]*accountState
	alerts        *alertSink
	fetchFailures map[string]int // 按账号计数，密钥更换后沿用，成功时清除
}

func newMatcher(cfg *Config, st *Store, alerts *alertSink) *Matcher {
	m := &Matcher{cfg: cfg, st: st, alerts: alerts, accs: map[string]*accountState{}, fetchFailures: map[string]int{}}
	m.accs[defaultAccountID] = &accountState{acc: defaultAccount(cfg), bc: newBinanceClient(cfg)}
	return m
}

// refresh 同步数据库里的账号：新增的建状态，停用的移除，密钥变更的重建客户端。
func (m *Matcher) refresh() []*accountState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if list, err := m.st.ListAccounts(true); err != nil {
		log.Printf("[error] 读取账号列表失败: %v", err)
	} else {
		live := map[string]bool{defaultAccountID: true}
		for _, a := range list {
			live[a.ID] = true
			as, ok := m.accs[a.ID]
			if !ok || as.acc.APIKey != a.APIKey || as.acc.APISecret != a.APISecret {
				as = &accountState{bc: newBinanceClientFor(m.cfg.BinanceAPIBase, a.APIKey, a.APISecret)}
				m.accs[a.ID] = as
			}
			as.acc = a
		}
		for id := range m.accs {
			if !live[id] {
				delete(m.accs, id)
			}
		}
	}
	out := make([]*accountState, 0, len(m.accs))
	for _, as := range m.accs {
		out = append(out, as)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].acc.ID < out[j].acc.ID })
	return out
}

// stateFor 取某账号的状态；刚创建还没被 refresh 到的账号即时加载。
func (m *Matcher) stateFor(id string) *accountState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if as, ok := m.accs[id]; ok {
		return as
	}
	if id != defaultAccountID {
		if a, err := m.st.GetAccount(id); err == nil && a.Status == "active" {
			as := &accountState{acc: a, bc: newBinanceClientFor(m.cfg.BinanceAPIBase, a.APIKey, a.APISecret)}
			m.accs[id] = as
			return as
		}
	}
	return nil
}

func (m *Matcher) run(ctx context.Context) {
	t := time.NewTicker(time.Duration(m.cfg.PollInterval) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := m.st.ExpireDue(m.cfg.SuffixCooldown); err != nil {
				log.Printf("[error] 过期处理失败: %v", err)
			} else if n > 0 {
				log.Printf("[info] %d 个订单已过期", n)
			}
			for _, as := range m.refresh() {
				polled, err := m.scan(as)
				m.record(as, polled, err)
			}
		}
	}
}

// record 把轮询结果写回账号表：成功每分钟最多写一次，错误只在内容变化时写。
func (m *Matcher) record(as *accountState, polled bool, err error) {
	if err != nil {
		log.Printf("[error] 账号 %s 流水扫描失败: %v", as.acc.ID, err)
	}
	if as.acc.ID == defaultAccountID || !polled {
		return
	}
	now := nowMs()
	if err != nil {
		if msg := truncate(err.Error(), 200); msg != as.lastErr {
			as.lastErr = msg
			m.st.AccountPolled(as.acc.ID, false, msg)
		}
		return
	}
	if as.lastErr != "" || now-as.lastOKWrite > 60000 {
		as.lastErr = ""
		as.lastOKWrite = now
		m.st.AccountPolled(as.acc.ID, true, "")
	}
}

const (
	fetchPageLimit  = 100 // 币安单页上限
	maxFetchWindows = 100 // 单次核销最多请求的窗口数，防止异常数据把轮询拖死
)

// fetchWindow 拉取自 startMs 以来的流水。接口单页最多 100 条且无游标：
// 窗口满页时二分切窗继续拉，不依赖接口返回顺序；同一毫秒超过一页则显式报错，
// 绝不静默漏单。
func (m *Matcher) fetchWindow(as *accountState, startMs int64) ([]payTxn, error) {
	type window struct{ start, end int64 } // end=0 表示不传 endTime（拉到最新）
	seen := map[string]bool{}
	var all []payTxn
	windows := []window{{start: startMs}}
	requests := 0
	for len(windows) > 0 {
		w := windows[len(windows)-1]
		windows = windows[:len(windows)-1]
		requests++
		if requests > maxFetchWindows {
			return nil, errors.New("流水窗口请求次数超过上限")
		}
		txns, err := as.bc.PayTransactions(w.start, w.end, fetchPageLimit)
		if err != nil {
			m.recordFetch(as, false)
			return nil, err
		}
		for _, t := range txns {
			key := t.OrderID
			if key == "" {
				key = t.TransactionID
			}
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			all = append(all, t)
		}
		if len(txns) < fetchPageLimit {
			continue
		}
		// 满页：这一窗里的行可能被截断，二分时间窗继续拉。
		end := w.end
		if end == 0 {
			end = nowMs()
		}
		if end <= w.start {
			return nil, errors.New("币安流水窗口截断且无法再二分")
		}
		mid := w.start + (end-w.start)/2
		windows = append(windows, window{start: mid + 1, end: w.end}, window{start: w.start, end: mid})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Time < all[j].Time })
	m.recordFetch(as, true)
	return all, nil
}

// 轮询与回填共用计数。整段分页读取完成后才算成功。
func (m *Matcher) recordFetch(as *accountState, success bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := as.acc.ID
	if m.accs[id] != as {
		return // 旧凭据上的在途请求
	}
	failures := m.fetchFailures[id]
	if success {
		delete(m.fetchFailures, id)
		if failures >= fetchFailureThreshold {
			m.alerts.emit(alertEvent{Type: "payment_history_fetch_failed", Status: "resolved", AccountID: id})
		}
		return
	}
	if failures < fetchFailureThreshold {
		m.fetchFailures[id] = failures + 1
		if failures+1 == fetchFailureThreshold {
			m.alerts.emit(alertEvent{Type: "payment_history_fetch_failed", Status: "firing", AccountID: id, ConsecutiveFailures: failures + 1})
		}
	}
}

// scan 扫描一个账号：没有待核销订单就不调币安接口（省权重）。返回是否真的拉取了流水。
func (m *Matcher) scan(as *accountState) (bool, error) {
	now := nowMs()
	graceMs := m.cfg.ExpiredGrace * 1000
	cands, err := m.st.CandidateOrders(as.acc.ID, now, graceMs)
	if err != nil {
		return false, err
	}
	if len(cands) == 0 {
		return false, nil
	}
	minCreated := cands[0].CreatedAt
	for _, o := range cands {
		if o.CreatedAt < minCreated {
			minCreated = o.CreatedAt
		}
	}
	txns, err := m.fetchWindow(as, minCreated)
	if err != nil {
		return true, err
	}
	m.mu.Lock()
	as.cache, as.cacheAt = txns, now
	m.mu.Unlock()
	for _, t := range txns {
		if err := m.applyTxn(as, t); err != nil {
			log.Printf("[error] 核销流水 %s 失败: %v", t.OrderID, err)
		}
	}
	return true, nil
}

// idStr 数字 ID 转字符串，0 视为缺失。
func idStr(v int64) string {
	if v <= 0 {
		return ""
	}
	return strconv64(v)
}

// payerOf 兼容字段 payer_id：binanceId 优先，缺失退回 counterpartyId（两者命名空间不同，需要稳定标识请用 counterparty_id）。
func payerOf(t payTxn) string {
	if t.PayerInfo.BinanceID > 0 {
		return strconv64(t.PayerInfo.BinanceID)
	}
	return strconv64(t.CounterpartyID)
}

const claimMaxAgeMs = int64(7 * 24 * 60 * 60 * 1000)

// validPaymentTime is checked even for cached transactions: a Binance order ID
// must not turn a payment from before this order into evidence for a new one.
// Allow a small forward clock skew between this server and Binance, never a
// transaction before order creation or at/after the end of its payment window.
func (m *Matcher) validPaymentTime(o *Order, t payTxn, now int64) bool {
	return t.Time > 0 && t.Time >= o.CreatedAt &&
		t.Time < o.ExpiresAt+m.cfg.ExpiredGrace*1000 && t.Time <= now+120*1000
}

// resolvePayment gives polling and public claims the same binding rules and
// priority. A claim cannot take an amount assigned to another order, even by
// supplying its own note. Ambiguous amounts or notes require merchant review.
func (m *Matcher) resolvePayment(cands []*Order, t payTxn, amt, now int64) (*Order, string) {
	cur := strings.ToUpper(t.Currency)
	var amountMatch, noteMatch *Order
	amountCount, noteCount := 0, 0
	note := strings.ToUpper(t.Note)
	for _, o := range cands {
		if o.Currency != cur || !m.validPaymentTime(o, t, now) {
			continue
		}
		if o.PayAmount == amt {
			amountMatch = o
			amountCount++
		}
		if o.NoteCode != "" && strings.Contains(note, o.NoteCode) {
			noteMatch = o
			noteCount++
		}
	}
	if amountCount == 1 {
		return amountMatch, "amount"
	}
	if amountCount > 1 {
		return nil, ""
	}
	if noteCount == 1 {
		return noteMatch, "note"
	}
	return nil, ""
}

// applyTxn 尝试用一笔流水核销该账号的订单（规则 ①②）。
func (m *Matcher) applyTxn(as *accountState, t payTxn) error {
	amt, err := parseAmount(t.Amount)
	if err != nil || amt <= 0 {
		return nil // 非入账
	}
	cur := strings.ToUpper(t.Currency)
	if !m.cfg.Currencies[cur] {
		return nil
	}
	if t.OrderID == "" {
		return nil
	}
	if done, err := m.st.Consumed(t.OrderID); err != nil || done {
		return err
	}
	now := nowMs()
	cands, err := m.st.CandidateOrders(as.acc.ID, now, m.cfg.ExpiredGrace*1000)
	if err != nil {
		return err
	}
	o, matchedBy := m.resolvePayment(cands, t, amt, now)
	if o == nil || (matchedBy == "note" && amt < o.BaseAmount) {
		// A small note-bound payment must not lock the order in a terminal
		// underpaid state. Leave it payable, without consuming this transaction.
		return nil
	}
	ok, err := m.st.Finish(o, "paid", matchedBy, t.OrderID, t.TransactionID, payerOf(t), t.PayerInfo.Name, idStr(t.PayerInfo.BinanceID), idStr(t.CounterpartyID), amt, m.cfg.SuffixCooldown)
	if errors.Is(err, ErrState) {
		return nil
	}
	if ok {
		log.Printf("[info] 订单 %s 已支付（%s 匹配）account=%s binanceOrderId=%s amount=%s %s", o.ID, matchedBy, as.acc.ID, t.OrderID, fmtAmount(amt), cur)
	}
	return err
}

type claimResult struct {
	Code   string // OK / NOT_FOUND / CONSUMED / CURRENCY / UNDERPAID / MISMATCH / TIME_WINDOW / STATE
	Status string // 处理后订单状态
}

// A poll can finish the same payment while a claim is in flight. Report the
// already-completed payment as success rather than a misleading CONSUMED error.
func (m *Matcher) currentClaimResult(o *Order, binanceOrderID, code string) (claimResult, error) {
	current, err := m.st.OrderByID(o.ID)
	if err != nil {
		return claimResult{}, err
	}
	if current.Status == "paid" && current.BinanceOrderID == binanceOrderID {
		return claimResult{Code: "OK", Status: "paid"}, nil
	}
	return claimResult{Code: code, Status: current.Status}, nil
}

// Claim 处理收银页回填的币安订单编号（规则 ③），只在订单所属账号的流水里找。
func (m *Matcher) Claim(o *Order, binanceOrderID string) (claimResult, error) {
	if o.Status == "paid" {
		return claimResult{Code: "OK", Status: "paid"}, nil
	}
	now := nowMs()
	if (o.Status != "pending" && o.Status != "expired") || now >= o.CreatedAt+claimMaxAgeMs {
		return claimResult{Code: "STATE", Status: o.Status}, nil
	}
	if done, err := m.st.Consumed(binanceOrderID); err != nil {
		return claimResult{}, err
	} else if done {
		return m.currentClaimResult(o, binanceOrderID, "CONSUMED")
	}
	as := m.stateFor(o.AccountID)
	if as == nil {
		return claimResult{}, errors.New("订单所属收款账号不可用")
	}
	// 先查缓存；未命中则强制现拉一次（付款可能刚到账，缓存虽新但没有它）
	find := func(txns []payTxn) *payTxn {
		for i := range txns {
			if txns[i].OrderID == binanceOrderID {
				return &txns[i]
			}
		}
		return nil
	}
	m.mu.Lock()
	hit := find(as.cache)
	m.mu.Unlock()
	if hit == nil {
		fresh, err := m.fetchWindow(as, o.CreatedAt)
		if err != nil {
			return claimResult{}, fmt.Errorf("%w: %w", errFetchHistory, err)
		}
		m.mu.Lock()
		as.cache, as.cacheAt = fresh, nowMs()
		m.mu.Unlock()
		hit = find(fresh)
	}
	if hit == nil {
		return claimResult{Code: "NOT_FOUND", Status: o.Status}, nil
	}
	t := *hit
	amt, err := parseAmount(t.Amount)
	if err != nil || amt <= 0 {
		return claimResult{Code: "NOT_FOUND", Status: o.Status}, nil
	}
	if strings.ToUpper(t.Currency) != o.Currency {
		return claimResult{Code: "CURRENCY", Status: o.Status}, nil
	}
	now = nowMs()
	if now >= o.CreatedAt+claimMaxAgeMs {
		return claimResult{Code: "STATE", Status: o.Status}, nil
	}
	if !m.validPaymentTime(o, t, now) {
		return claimResult{Code: "TIME_WINDOW", Status: o.Status}, nil
	}
	// Resolve against every order whose payment window covers this transaction,
	// including on-time payments being recovered after the automatic grace period.
	cands, err := m.st.CandidateOrders(o.AccountID, t.Time, m.cfg.ExpiredGrace*1000)
	if err != nil {
		return claimResult{}, err
	}
	bound, matchedBy := m.resolvePayment(cands, t, amt, now)
	if bound == nil || bound.ID != o.ID {
		return m.currentClaimResult(o, binanceOrderID, "MISMATCH")
	}
	if matchedBy == "note" && amt < o.BaseAmount {
		return claimResult{Code: "UNDERPAID", Status: o.Status}, nil
	}
	ok, err := m.st.Finish(o, "paid", "claim", t.OrderID, t.TransactionID, payerOf(t), t.PayerInfo.Name, idStr(t.PayerInfo.BinanceID), idStr(t.CounterpartyID), amt, m.cfg.SuffixCooldown)
	if errors.Is(err, ErrState) {
		return m.currentClaimResult(o, binanceOrderID, "STATE")
	}
	if err != nil {
		return claimResult{}, err
	}
	if !ok {
		return m.currentClaimResult(o, binanceOrderID, "CONSUMED")
	}
	log.Printf("[info] 订单 %s → paid（回填匹配）account=%s binanceOrderId=%s", o.ID, o.AccountID, t.OrderID)
	return claimResult{Code: "OK", Status: "paid"}, nil
}

func strconv64(v int64) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatInt(v, 10)
}
