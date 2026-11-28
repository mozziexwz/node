package control

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// signedNotify sends an arbitrary signed callback for the fixture channel.
func (f *seatFixture) signedNotify(handler http.Handler, method string, values url.Values, mutate func(*http.Request)) *httptest.ResponseRecorder {
	values.Set("pid", "123")
	values.Set("type", "alipay")
	values.Set("trade_status", "TRADE_SUCCESS")
	values.Set("sign_type", "MD5")
	values.Del("sign")
	sig, _ := paymentSign(values, "v1", f.secret)
	values.Set("sign", sig)
	var r *http.Request
	if method == "POST" {
		r = httptest.NewRequest("POST", "/api/payments/epay/alipay/notify", strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest("GET", "/api/payments/epay/alipay/notify?"+values.Encode(), nil)
	}
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func (f *seatFixture) conflicts() map[string]PaymentConflict {
	out := map[string]PaymentConflict{}
	f.view(func(s *State) {
		for _, c := range ListDocs[PaymentConflict](s, "payment_conflicts") {
			out[c.ID] = c
		}
	})
	return out
}

func TestPaymentConflictSixKindsAcknowledged(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("conflict-member")
	f.update(func(s *State) error {
		return SaveDoc(s, "payment_channels", "wxpay", PaymentChannel{ID: "wxpay", Type: "wxpay", Version: "v1", MerchantID: "123", Enabled: true})
	})
	a := f.created(u, "plan", "alipay", "conflict-order-a")
	f.notifyOK(a.ID, "paid-trade-a")
	b := f.created(u, "plan", "alipay", "conflict-order-b")
	f.update(func(s *State) error {
		o, _ := LoadDoc[Order](s, "orders", b.ID)
		o.ChannelID = "wxpay"
		return SaveDoc(s, "orders", o.ID, o)
	})
	c := f.created(f.member("conflict-member-2"), "plan", "alipay", "conflict-order-c")
	cases := []struct {
		reason string
		values url.Values
	}{
		{"order_missing", url.Values{"out_trade_no": {"restored-away"}, "money": {"1.00"}, "trade_no": {"t-missing"}}},
		{"channel_mismatch", url.Values{"out_trade_no": {b.ID}, "money": {"1.00"}, "trade_no": {"t-channel"}}},
		{"amount_mismatch", url.Values{"out_trade_no": {c.ID}, "money": {"12.34"}, "trade_no": {"t-amount"}}},
		{"currency_mismatch", url.Values{"out_trade_no": {c.ID}, "money": {"1.00"}, "currency": {"usd"}, "trade_no": {"t-currency"}}},
		{"trade_reused", url.Values{"out_trade_no": {c.ID}, "money": {"1.00"}, "trade_no": {"paid-trade-a"}}},
		{"trade_mismatch", url.Values{"out_trade_no": {a.ID}, "money": {"1.00"}, "trade_no": {"t-second-payment"}}},
	}
	before := map[string]Order{a.ID: f.orderState(a.ID), b.ID: f.orderState(b.ID), c.ID: f.orderState(c.ID)}
	for _, tc := range cases {
		w := f.signedNotify(f.mux, "GET", tc.values, nil)
		if w.Code != 200 || w.Body.String() != "success" {
			t.Fatalf("%s: %d %s", tc.reason, w.Code, w.Body.String())
		}
		conflict, ok := f.conflicts()[paymentConflictID("alipay", tc.values.Get("trade_no"))]
		if !ok || conflict.Reason != tc.reason || conflict.State != "open" || conflict.Count != 1 || conflict.ChannelID != "alipay" {
			t.Fatalf("%s record: %+v", tc.reason, conflict)
		}
		if tc.reason == "amount_mismatch" && conflict.AmountCents != 1234 {
			t.Fatalf("fractional amount not kept: %+v", conflict)
		}
		if tc.reason == "currency_mismatch" && conflict.Currency != "USD" {
			t.Fatalf("currency not kept: %+v", conflict)
		}
	}
	for id, o := range before {
		if got := f.orderState(id); got.State != o.State || got.TradeNo != o.TradeNo {
			t.Fatalf("conflict changed order %s: %+v", id, got)
		}
	}
	f.view(func(s *State) {
		if len(s.Docs["payment_trades"]) != 1 {
			t.Fatalf("conflicts wrote trade dedup records: %d", len(s.Docs["payment_trades"]))
		}
		if err := validateOfflineFinancialReferences(s); err != nil {
			t.Fatalf("restore rejects conflict records: %v", err)
		}
	})
}

func TestPaymentConflictLongTradeNumbersAndReplay(t *testing.T) {
	f := newSeatFixture(t)
	long := strings.Repeat("长/%号", 40)
	first, second := long+"-tail-1", long+"-tail-2"
	for _, trade := range []string{first, second, first, first} {
		w := f.signedNotify(f.mux, "POST", url.Values{"out_trade_no": {strings.Repeat("o", 300)}, "money": {"9.99"}, "trade_no": {trade}}, nil)
		if w.Code != 200 || w.Body.String() != "success" {
			t.Fatalf("long trade: %d %s", w.Code, w.Body.String())
		}
	}
	records := f.conflicts()
	if len(records) != 2 {
		t.Fatalf("records: %d", len(records))
	}
	one := records[paymentConflictID("alipay", first)]
	if one.Count != 3 || !one.Truncated || len(one.TradeNo) > paymentConflictFieldBytes || len(one.OutTradeNo) > paymentConflictFieldBytes || !strings.HasPrefix(long, one.TradeNo) || one.LastSeenAt < one.FirstSeenAt {
		t.Fatalf("long record: %+v", one)
	}
	firstSeen := one.FirstSeenAt
	// Resolve, then replay: the record stays resolved.
	w := commerceTestRequest(f.mux, seatAdmin, "POST", "/api/admin/payment-conflicts/"+one.ID+"/resolve", map[string]any{"note": "已在网关退款", "refundReference": "RF-LONG-001"})
	if w.Code != 200 {
		t.Fatalf("resolve: %d %s", w.Code, w.Body.String())
	}
	f.signedNotify(f.mux, "GET", url.Values{"out_trade_no": {"x"}, "money": {"9.99"}, "trade_no": {first}}, nil)
	one = f.conflicts()[one.ID]
	if one.State != "resolved" || one.Count != 4 || one.FirstSeenAt != firstSeen || one.RefundReference != "RF-LONG-001" {
		t.Fatalf("replay reopened or rewrote a resolved record: %+v", one)
	}
	// Concurrent resolution: one wins.
	other := records[paymentConflictID("alipay", second)]
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = commerceTestRequest(f.mux, seatAdmin, "POST", "/api/admin/payment-conflicts/"+other.ID+"/resolve", map[string]any{"note": "并发结案", "refundReference": "RF-RACE-01"}).Code
		}(i)
	}
	wg.Wait()
	if !(codes[0] == 200 && codes[1] == 409 || codes[0] == 409 && codes[1] == 200) {
		t.Fatalf("concurrent resolve: %v", codes)
	}
	if n := f.auditCount("commerce_audit", "payment_conflict.resolve", ""); n != 2 {
		t.Fatalf("conflict audits: %d", n)
	}
	for _, body := range []map[string]any{{"note": "x", "refundReference": "RF-0001"}, {"note": "结案", "refundReference": "abc"}} {
		if w := commerceTestRequest(f.mux, seatAdmin, "POST", "/api/admin/payment-conflicts/"+other.ID+"/resolve", body); w.Code != 400 {
			t.Fatalf("invalid resolve %v: %d", body, w.Code)
		}
	}
	if w := commerceTestRequest(f.mux, &User{ID: "m", Role: "member", Status: "active"}, "GET", "/api/admin/payment-conflicts", nil); w.Code != 403 {
		t.Fatalf("member list: %d", w.Code)
	}
	list := commerceTestRequest(f.mux, seatAdmin, "GET", "/api/admin/payment-conflicts?state=open", nil)
	if list.Code != 200 || strings.Contains(list.Body.String(), one.ID) {
		t.Fatalf("open filter: %s", list.Body.String())
	}
}

func TestPaymentConflictBadSignatureWritesNothing(t *testing.T) {
	f := newSeatFixture(t)
	values := url.Values{"pid": {"123"}, "out_trade_no": {"missing"}, "money": {"1.00"}, "type": {"alipay"}, "trade_no": {"forged"}, "trade_status": {"TRADE_SUCCESS"}, "sign": {"00"}}
	if w := commerceTestRequest(f.mux, nil, "GET", "/api/payments/epay/alipay/notify?"+values.Encode(), nil); w.Code == 200 {
		t.Fatalf("forged callback accepted: %d", w.Code)
	}
	if len(f.conflicts()) != 0 {
		t.Fatal("forged callback recorded a conflict")
	}
	// An unparsable amount is a parameter failure, not a conflict.
	if w := f.signedNotify(f.mux, "GET", url.Values{"out_trade_no": {"missing"}, "money": {"1.001"}, "trade_no": {"bad-money"}}, nil); w.Code == 200 {
		t.Fatalf("bad amount accepted: %d", w.Code)
	}
	if len(f.conflicts()) != 0 {
		t.Fatal("bad amount recorded a conflict")
	}
	s := newState()
	if err := SaveDoc(s, "payment_conflicts", "bad", PaymentConflict{ID: "bad", ChannelID: "c", Reason: "order_missing", State: "open", Count: 1, FirstSeenAt: 1, LastSeenAt: 1}); err != nil {
		t.Fatal(err)
	}
	if validateOfflineFinancialReferences(s) == nil {
		t.Fatal("restore accepted a malformed conflict record")
	}
}

func TestPaymentConflictCallbackSkipsBrowserChecks(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("browser-member")
	o := f.created(u, "plan", "alipay", "browser-order-1")
	handler := f.a.Authenticate(f.mux)
	token := strings.Repeat("s", 40)
	f.update(func(s *State) error {
		s.Users[seatAdmin.ID].Email = "1000@qq.com"
		newSession(s, seatAdmin.ID, token, "csrf-token-value")
		return nil
	})
	cookie := &http.Cookie{Name: "msboost_session", Value: token}
	w := f.signedNotify(handler, "POST", url.Values{"out_trade_no": {o.ID}, "money": {"1.00"}, "trade_no": {"browser-trade"}}, func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		r.AddCookie(cookie)
	})
	if w.Code != 200 || w.Body.String() != "success" || f.orderState(o.ID).State != "paid" {
		t.Fatalf("cross-site signed callback: %d %s", w.Code, w.Body.String())
	}
	// Ordinary admin writes keep the origin and CSRF checks.
	write := func(origin, csrf string) int {
		r := httptest.NewRequest("PUT", "/api/admin/plans/plan", bytes.NewBufferString(`{}`))
		r.Header.Set("Content-Type", "application/json")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if csrf != "" {
			r.Header.Set("X-CSRF-Token", csrf)
		}
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r.WithContext(context.Background()))
		return rec.Code
	}
	if code := write("https://evil.example", "csrf-token-value"); code != 403 {
		t.Fatalf("cross-origin admin write: %d", code)
	}
	if code := write("", ""); code != 403 {
		t.Fatalf("admin write without CSRF: %d", code)
	}
	// The whole-site backup gate still answers 503 before the signature.
	f.update(func(s *State) error {
		return SaveDoc(s, backupPauseCollection, "default", backupPauseGate{Version: 1, TokenHash: tokenHash("gate-token-value-0123456789abcdef"), AcquiredAt: time.Now().UnixMilli()})
	})
	if w := f.signedNotify(handler, "POST", url.Values{"out_trade_no": {o.ID}, "money": {"1.00"}, "trade_no": {"gate-trade"}}, nil); w.Code != 503 {
		t.Fatalf("callback during backup freeze: %d", w.Code)
	}
}
