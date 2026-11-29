package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

var seatAdmin = &User{ID: "seat-admin", Role: "admin", Status: "active"}

type seatFixture struct {
	t      *testing.T
	a      *App
	mux    *http.ServeMux
	secret paymentSecrets
}

func newSeatFixture(t *testing.T) *seatFixture {
	t.Helper()
	a, mux, _ := commerceTestApp(t)
	a.RegisterIdentity(mux)
	secret := paymentSecrets{MerchantKey: "synthetic-seat-secret"}
	raw, _ := json.Marshal(secret)
	sealed, err := a.Seal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Update(func(s *State) error {
		s.Users[seatAdmin.ID] = &User{ID: seatAdmin.ID, Email: "1000@qq.com", Role: "admin", Status: "active"}
		return SaveDoc(s, "payment_channels", "alipay", PaymentChannel{ID: "alipay", Name: "alipay", Type: "alipay", Version: "v1", Gateway: "https://gateway.invalid", MerchantID: "123", SealedSecrets: sealed, Enabled: true})
	}); err != nil {
		t.Fatal(err)
	}
	return &seatFixture{t: t, a: a, mux: mux, secret: secret}
}

func (f *seatFixture) update(fn func(s *State) error) {
	f.t.Helper()
	if err := f.a.Store.Update(fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *seatFixture) view(fn func(s *State)) {
	f.t.Helper()
	if err := f.a.Store.View(func(s *State) error { fn(s); return nil }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *seatFixture) plan(id string, limit int64) {
	f.t.Helper()
	f.update(func(s *State) error {
		return SaveDoc(s, "plans", id, Plan{ID: id, Name: "席位" + id, PriceCents: 100, Days: 1, TrafficBytes: commerceGB, RateMbps: 1, Enabled: true, Level: 1, Version: 1, MaxActiveHolders: limit})
	})
}

func (f *seatFixture) member(id string) *User {
	f.t.Helper()
	u := &User{ID: id, Email: id + "@example.com", Role: "member", Status: "active", RateMbps: 1, BalanceCents: 10000, OnlinePaymentAllowed: true}
	f.update(func(s *State) error { stored := *u; s.Users[id] = &stored; return nil })
	return u
}

func (f *seatFixture) holder(id, planID string) *User {
	f.t.Helper()
	u := f.member(id)
	f.update(func(s *State) error {
		s.Users[id].PlanID = planID
		s.Users[id].ExpiresAt = time.Now().Add(5 * 24 * time.Hour).UnixMilli()
		s.Users[id].TrafficTotal = commerceGB
		return nil
	})
	return u
}

func (f *seatFixture) order(u *User, planID, channel, key string) *httptest.ResponseRecorder {
	return commerceTestRequest(f.mux, u, "POST", "/api/orders", map[string]any{"planId": planID, "channelId": channel, "requestId": key, "confirmReplace": true})
}

func (f *seatFixture) created(u *User, planID, channel, key string) orderView {
	f.t.Helper()
	w := f.order(u, planID, channel, key)
	if w.Code != 201 {
		f.t.Fatalf("order %s for %s: %d %s", key, u.ID, w.Code, w.Body.String())
	}
	var o orderView
	if err := json.Unmarshal(w.Body.Bytes(), &o); err != nil {
		f.t.Fatal(err)
	}
	return o
}

func (f *seatFixture) notify(orderID, tradeNo string) *httptest.ResponseRecorder {
	var amount int64
	f.view(func(s *State) {
		o, _ := LoadDoc[Order](s, "orders", orderID)
		amount = o.AmountCents
	})
	values := url.Values{"pid": {"123"}, "out_trade_no": {orderID}, "money": {centsString(amount)}, "type": {"alipay"}, "trade_no": {tradeNo}, "trade_status": {"TRADE_SUCCESS"}, "sign_type": {"MD5"}}
	sig, _ := paymentSign(values, "v1", f.secret)
	values.Set("sign", sig)
	return commerceTestRequest(f.mux, nil, "GET", "/api/payments/epay/alipay/notify?"+values.Encode(), nil)
}

func (f *seatFixture) notifyOK(orderID, tradeNo string) {
	f.t.Helper()
	if w := f.notify(orderID, tradeNo); w.Code != 200 || w.Body.String() != "success" {
		f.t.Fatalf("notify %s: %d %s", orderID, w.Code, w.Body.String())
	}
}

func (f *seatFixture) orderState(id string) Order {
	f.t.Helper()
	var o Order
	f.view(func(s *State) { o, _ = LoadDoc[Order](s, "orders", id) })
	return o
}

func (f *seatFixture) setLimit(planID string, limit int64) {
	f.t.Helper()
	var p Plan
	f.view(func(s *State) { p, _ = LoadDoc[Plan](s, "plans", planID) })
	w := commerceTestRequest(f.mux, seatAdmin, "PUT", "/api/admin/plans/"+planID, map[string]any{"name": p.Name, "priceCents": p.PriceCents, "days": p.Days, "trafficBytes": p.TrafficBytes, "rateMbps": p.RateMbps, "enabled": p.Enabled, "level": p.Level, "maxActiveHolders": limit})
	if w.Code != 200 {
		f.t.Fatalf("set limit: %d %s", w.Code, w.Body.String())
	}
}

func (f *seatFixture) memberOrder(u *User, id string) orderView {
	f.t.Helper()
	w := commerceTestRequest(f.mux, u, "GET", "/api/orders/"+id, nil)
	var o orderView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &o) != nil {
		f.t.Fatalf("member order: %d %s", w.Code, w.Body.String())
	}
	return o
}

func (f *seatFixture) patchUser(id string, body map[string]any) *httptest.ResponseRecorder {
	return commerceTestRequest(f.mux, seatAdmin, "PATCH", "/api/admin/users/"+id, body)
}

func TestCommerceSeatLastSeatRace(t *testing.T) {
	for _, mode := range []string{"balance", "online", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			f := newSeatFixture(t)
			f.plan("plan", 1)
			members := make([]*User, 10)
			for i := range members {
				members[i] = f.member(fmt.Sprintf("race-%02d", i))
			}
			codes := make([]int, len(members))
			var wg sync.WaitGroup
			for i, m := range members {
				channel := "balance"
				if mode == "online" || mode == "mixed" && i%2 == 1 {
					channel = "alipay"
				}
				wg.Add(1)
				go func(i int, m *User, channel string) {
					defer wg.Done()
					w := f.order(m, "plan", channel, fmt.Sprintf("race-order-%02d", i))
					codes[i] = w.Code
					if w.Code != 201 && (w.Code != 409 || !strings.Contains(w.Body.String(), "名额已满")) {
						t.Errorf("member %d: %d %s", i, w.Code, w.Body.String())
					}
				}(i, m, channel)
			}
			wg.Wait()
			winners := 0
			for _, code := range codes {
				if code == 201 {
					winners++
				}
			}
			if winners != 1 {
				t.Fatalf("%d members got the last seat: %v", winners, codes)
			}
			f.view(func(s *State) {
				usage := buildPlanSeatUsage(s, time.Now().UnixMilli())
				if usage.activeHolders("plan")+usage.reservedSeats("plan") != 1 {
					t.Errorf("seat count %d + %d", usage.activeHolders("plan"), usage.reservedSeats("plan"))
				}
				ledger := ListDocs[LedgerEntry](s, "ledger")
				for i, m := range members {
					if codes[i] != 201 && s.Users[m.ID].BalanceCents != 10000 {
						t.Errorf("loser %s balance changed", m.ID)
					}
				}
				if len(ledger) > 1 {
					t.Errorf("losers wrote ledger entries: %d", len(ledger))
				}
			})
		})
	}
	t.Run("limit two", func(t *testing.T) {
		f := newSeatFixture(t)
		f.plan("plan", 2)
		for i := 0; i < 4; i++ {
			w := f.order(f.member(fmt.Sprintf("seq-%d", i)), "plan", "balance", fmt.Sprintf("seq-order-%d", i))
			if (i < 2) != (w.Code == 201) {
				t.Fatalf("order %d: %d %s", i, w.Code, w.Body.String())
			}
		}
	})
}

func TestCommerceSeatRenewSwitchRelease(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("a", 1)
	f.plan("b", 1)
	holder := f.holder("holder", "a")
	newcomer := f.member("newcomer")
	if w := f.order(newcomer, "a", "balance", "newcomer-a-1"); w.Code != 409 || !strings.Contains(w.Body.String(), "名额已满") {
		t.Fatalf("full plan admitted a newcomer: %d %s", w.Code, w.Body.String())
	}
	// The existing holder renews a full plan.
	f.created(holder, "a", "balance", "holder-renew-a")
	// Email and the per-user cap still apply to a seat-exempt holder.
	f.update(func(s *State) error { s.Settings["purchaseRequireVerifiedEmail"] = true; return nil })
	if w := f.order(holder, "a", "balance", "holder-renew-email"); w.Code != 409 || !strings.Contains(w.Body.String(), "验证邮箱") {
		t.Fatalf("seat exemption skipped email: %d %s", w.Code, w.Body.String())
	}
	f.update(func(s *State) error { s.Settings["purchaseRequireVerifiedEmail"] = false; return nil })
	// Switching A -> B releases A within the same fulfillment.
	f.created(holder, "b", "balance", "holder-switch-b")
	f.created(newcomer, "a", "balance", "newcomer-a-2")
	f.view(func(s *State) {
		u := s.Users[holder.ID]
		if u.PlanID != "b" {
			t.Fatalf("switch did not move plan: %+v", u)
		}
		usage := buildPlanSeatUsage(s, u.ExpiresAt)
		if usage.isHolder("b", holder.ID) {
			t.Fatal("holder still occupies the seat at ExpiresAt == now")
		}
		if !buildPlanSeatUsage(s, u.ExpiresAt-1).isHolder("b", holder.ID) {
			t.Fatal("holder lost the seat before expiry")
		}
	})
	third := f.member("third")
	if w := f.order(third, "b", "balance", "third-b-1"); w.Code != 409 {
		t.Fatalf("B admitted a third member: %d", w.Code)
	}
	if w := f.patchUser(holder.ID, map[string]any{"status": "suspended"}); w.Code != 200 {
		t.Fatalf("suspend: %d %s", w.Code, w.Body.String())
	}
	f.created(third, "b", "balance", "third-b-2")
	if w := commerceTestRequest(f.mux, seatAdmin, "DELETE", "/api/admin/users/"+newcomer.ID, nil); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	f.created(f.member("fourth"), "a", "balance", "fourth-a")
}

func TestCommerceSeatSuspendRestoreAndForce(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 1)
	f.plan("open", 0)
	a := f.holder("member-a", "plan")
	renewal := f.created(a, "plan", "alipay", "a-online-renewal")
	if renewal.PaymentURL == "" || renewal.SeatWaitlisted {
		t.Fatalf("holder renewal lost its payment link: %+v", renewal)
	}
	if w := f.patchUser(a.ID, map[string]any{"status": "suspended"}); w.Code != 200 {
		t.Fatalf("suspend: %d %s", w.Code, w.Body.String())
	}
	if o := f.orderState(renewal.ID); o.State != "cancelled" || o.CancelledAt == 0 || o.PaymentURL != "" {
		t.Fatalf("suspension kept a pending order: %+v", o)
	}
	b := f.member("member-b")
	f.created(b, "plan", "balance", "b-takes-seat")
	f.notifyOK(renewal.ID, "late-trade-a")
	if o := f.orderState(renewal.ID); o.State != "paid_review" || o.TradeNo != "late-trade-a" {
		t.Fatalf("late payment for a cancelled order: %+v", o)
	}
	w := f.patchUser(a.ID, map[string]any{"status": "active"})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "席位plan") || !strings.Contains(w.Body.String(), "在持 1") || !strings.Contains(w.Body.String(), "预占 0") || !strings.Contains(w.Body.String(), "上限 1") {
		t.Fatalf("restore over a full seat: %d %s", w.Code, w.Body.String())
	}
	f.view(func(s *State) {
		if s.Users[a.ID].Status != "suspended" {
			t.Fatal("rejected restore changed the account")
		}
	})
	// A legacy account (no PlanID) whose entitlement expired, inferred from
	// its latest paid order.
	c := f.member("member-c")
	expiredAt := time.Now().Add(-time.Hour).UnixMilli()
	f.update(func(s *State) error {
		s.Users[c.ID].ExpiresAt = expiredAt
		return SaveDoc(s, "orders", "c-paid", Order{ID: "c-paid", UserID: c.ID, Plan: Plan{ID: "plan", Name: "席位plan"}, State: "paid", ChannelID: "balance", PaidAt: 1, CreatedAt: 1})
	})
	extend := time.Now().Add(48 * time.Hour).UnixMilli()
	if w := f.patchUser(c.ID, map[string]any{"expiresAt": extend}); w.Code != 409 {
		t.Fatalf("extending an expired legacy holder: %d %s", w.Code, w.Body.String())
	}
	f.view(func(s *State) {
		if s.Users[c.ID].ExpiresAt != expiredAt {
			t.Fatal("rejected extension changed the expiry")
		}
	})
	if w := f.patchUser(c.ID, map[string]any{"expiresAt": extend, "forceExceedSeats": true}); w.Code != 400 {
		t.Fatalf("force without a reason: %d %s", w.Code, w.Body.String())
	}
	if w := f.patchUser(c.ID, map[string]any{"expiresAt": extend, "forceExceedSeats": true, "reason": "补偿用户"}); w.Code != 200 {
		t.Fatalf("forced extension: %d %s", w.Code, w.Body.String())
	}
	forced := 0
	f.view(func(s *State) {
		for _, entry := range ListDocs[map[string]any](s, "audit") {
			if entry["action"] == "user.save.force_exceed_seats" && entry["target"] == c.ID {
				forced++
			}
		}
	})
	if forced != 1 {
		t.Fatalf("force audit entries: %d", forced)
	}
	// An ordinary edit of a valid holder needs no free seat.
	if w := f.patchUser(b.ID, map[string]any{"rateMbps": 7}); w.Code != 200 {
		t.Fatalf("plain holder edit: %d %s", w.Code, w.Body.String())
	}
	// Once B releases the seat (and C's forced seat too), A restores normally
	// without writing the force audit.
	if w := f.patchUser(b.ID, map[string]any{"status": "suspended"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := f.patchUser(c.ID, map[string]any{"status": "suspended"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := f.patchUser(a.ID, map[string]any{"status": "active"}); w.Code != 200 {
		t.Fatalf("restore after release: %d %s", w.Code, w.Body.String())
	}
	// Revoking only online payment keeps an issued order payable.
	d := f.member("member-d")
	pending := f.created(d, "open", "alipay", "d-open-order")
	if w := f.patchUser(d.ID, map[string]any{"onlinePaymentAllowed": false}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if o := f.orderState(pending.ID); o.State != "pending" {
		t.Fatalf("revoking payment cancelled an order: %+v", o)
	}
	f.notifyOK(pending.ID, "d-trade")
	if o := f.orderState(pending.ID); o.State != "paid" {
		t.Fatalf("valid callback after revoking payment: %+v", o)
	}
}

func TestCommerceSeatLegacyClientSave(t *testing.T) {
	f := newSeatFixture(t)
	base := map[string]any{"name": "旧版保存", "priceCents": 100, "days": 1, "trafficBytes": commerceGB, "rateMbps": 1, "enabled": true, "level": 1}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	w := commerceTestRequest(f.mux, seatAdmin, "POST", "/api/admin/plans", base)
	var p Plan
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.MaxActiveHolders != 0 {
		t.Fatalf("create without field: %d %s", w.Code, w.Body.String())
	}
	limit := func() int64 {
		var got Plan
		f.view(func(s *State) { got, _ = LoadDoc[Plan](s, "plans", p.ID) })
		return got.MaxActiveHolders
	}
	if w := commerceTestRequest(f.mux, seatAdmin, "PUT", "/api/admin/plans/"+p.ID, with(map[string]any{"maxActiveHolders": 5})); w.Code != 200 || limit() != 5 {
		t.Fatalf("set 5: %d %s", w.Code, w.Body.String())
	}
	// An old page sends only its known fields plus the fields it echoes back.
	if w := commerceTestRequest(f.mux, seatAdmin, "PUT", "/api/admin/plans/"+p.ID, with(map[string]any{"name": "改名", "id": p.ID, "version": 2, "createdAt": p.CreatedAt})); w.Code != 200 || limit() != 5 {
		t.Fatalf("legacy save cleared the limit: %d %s limit=%d", w.Code, w.Body.String(), limit())
	}
	if w := commerceTestRequest(f.mux, seatAdmin, "PUT", "/api/admin/plans/"+p.ID, with(map[string]any{"maxActiveHolders": nil})); w.Code != 200 || limit() != 5 {
		t.Fatalf("null cleared the limit: %d", w.Code)
	}
	for _, bad := range []any{-1, 1000001, "5", 1.5} {
		if w := commerceTestRequest(f.mux, seatAdmin, "PUT", "/api/admin/plans/"+p.ID, with(map[string]any{"maxActiveHolders": bad})); w.Code != 400 || limit() != 5 {
			t.Fatalf("accepted %v: %d", bad, w.Code)
		}
	}
	if w := commerceTestRequest(f.mux, seatAdmin, "PUT", "/api/admin/plans/"+p.ID, with(map[string]any{"maxActiveHolders": 0})); w.Code != 200 || limit() != 0 {
		t.Fatalf("explicit 0: %d", w.Code)
	}
	audits := 0
	f.view(func(s *State) {
		for _, entry := range ListDocs[map[string]any](s, "commerce_audit") {
			if entry["action"] == "plans.save" {
				audits++
			}
		}
	})
	if audits < 5 {
		t.Fatalf("plans.save audits: %d", audits)
	}
	// Old backups decode as unlimited; restore rejects out-of-range values.
	var legacy Plan
	if err := json.Unmarshal([]byte(`{"id":"old","name":"old"}`), &legacy); err != nil || legacy.MaxActiveHolders != 0 {
		t.Fatal("old plan record is not unlimited")
	}
	for _, bad := range []int64{-1, 1000001} {
		s := newState()
		if err := SaveDoc(s, "plans", "p", Plan{ID: "p", MaxActiveHolders: bad}); err != nil {
			t.Fatal(err)
		}
		if validateOfflineFinancialReferences(s) == nil {
			t.Fatalf("offline restore accepted plan limit %d", bad)
		}
		s = newState()
		if err := SaveDoc(s, "orders", "o", Order{ID: "o", UserID: "gone", ChannelID: "balance", Plan: Plan{ID: "p", MaxActiveHolders: bad}}); err != nil {
			t.Fatal(err)
		}
		if validateOfflineFinancialReferences(s) == nil {
			t.Fatalf("offline restore accepted snapshot limit %d", bad)
		}
	}
	s := newState()
	for _, state := range []string{"cancelled", "refund_pending", "refunded"} {
		if err := SaveDoc(s, "orders", state, Order{ID: state, UserID: "deleted-user", ChannelID: "balance", State: state, Plan: Plan{ID: "p", MaxActiveHolders: 3}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveDoc(s, "payment_trades", "balance:t", "refunded"); err != nil {
		t.Fatal(err)
	}
	if err := validateOfflineFinancialReferences(s); err != nil {
		t.Fatalf("restore rejected new order states: %v", err)
	}
}

// seatPendingPair creates two online pending orders A (earlier) and B on a
// plan, then lowers the limit to one so only A keeps its reservation.
func seatPendingPair(t *testing.T) (*seatFixture, *User, *User, orderView, orderView) {
	f := newSeatFixture(t)
	f.plan("plan", 2)
	a, b := f.member("pair-a"), f.member("pair-b")
	oa := f.created(a, "plan", "alipay", "pair-order-a")
	time.Sleep(2 * time.Millisecond)
	ob := f.created(b, "plan", "alipay", "pair-order-b")
	f.setLimit("plan", 1)
	return f, a, b, oa, ob
}

func TestCommerceSeatDowngradeOrdering(t *testing.T) {
	t.Run("later order pays first", func(t *testing.T) {
		f, a, b, oa, ob := seatPendingPair(t)
		if v := f.memberOrder(a, oa.ID); v.SeatWaitlisted || v.PaymentURL == "" {
			t.Fatalf("earliest order lost its seat: %+v", v)
		}
		if v := f.memberOrder(b, ob.ID); !v.SeatWaitlisted || v.PaymentURL != "" {
			t.Fatalf("waitlisted order still payable: %+v", v)
		}
		f.notifyOK(ob.ID, "trade-b")
		if o := f.orderState(ob.ID); o.State != "paid_review" || !strings.Contains(o.ReviewReason, "名额") {
			t.Fatalf("waitlisted payment: %+v", o)
		}
		f.notifyOK(oa.ID, "trade-a")
		if o := f.orderState(oa.ID); o.State != "paid" {
			t.Fatalf("reserved payment: %+v", o)
		}
	})
	t.Run("earlier order pays first", func(t *testing.T) {
		f, _, _, oa, ob := seatPendingPair(t)
		f.notifyOK(oa.ID, "trade-a")
		f.notifyOK(ob.ID, "trade-b")
		if f.orderState(oa.ID).State != "paid" || f.orderState(ob.ID).State != "paid_review" {
			t.Fatal("only the earliest order may redeem")
		}
	})
	t.Run("same millisecond breaks ties by id", func(t *testing.T) {
		f := newSeatFixture(t)
		f.plan("plan", 1)
		x, y := f.member("tie-x"), f.member("tie-y")
		now := time.Now().UnixMilli()
		f.update(func(s *State) error {
			for id, u := range map[string]*User{"tie-order-b": x, "tie-order-a": y} {
				if err := SaveDoc(s, "orders", id, Order{ID: id, UserID: u.ID, Plan: Plan{ID: "plan"}, AmountCents: 100, Currency: "CNY", ChannelID: "alipay", State: "pending", CreatedAt: now, ExpiresAt: now + 30*60*1000, PaymentURL: "https://gateway.invalid/pay"}); err != nil {
					return err
				}
			}
			return nil
		})
		f.notifyOK("tie-order-b", "tie-trade-b")
		f.notifyOK("tie-order-a", "tie-trade-a")
		if f.orderState("tie-order-a").State != "paid" || f.orderState("tie-order-b").State != "paid_review" {
			t.Fatal("tie not broken by order id")
		}
	})
	t.Run("cancel promotes the next order", func(t *testing.T) {
		f, a, b, oa, ob := seatPendingPair(t)
		if w := commerceTestRequest(f.mux, a, "POST", "/api/orders/"+oa.ID+"/cancel", nil); w.Code != 200 {
			t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
		}
		if v := f.memberOrder(b, ob.ID); v.SeatWaitlisted || v.PaymentURL == "" {
			t.Fatalf("waitlist not promoted: %+v", v)
		}
		f.notifyOK(ob.ID, "trade-b")
		if f.orderState(ob.ID).State != "paid" {
			t.Fatal("promoted order not fulfilled")
		}
	})
	t.Run("expiry promotes the next order", func(t *testing.T) {
		f, _, b, oa, ob := seatPendingPair(t)
		f.update(func(s *State) error {
			o, _ := LoadDoc[Order](s, "orders", oa.ID)
			o.ExpiresAt = time.Now().UnixMilli() - 1
			return SaveDoc(s, "orders", o.ID, o)
		})
		if v := f.memberOrder(b, ob.ID); v.SeatWaitlisted {
			t.Fatal("expired order still holds the reservation")
		}
	})
	t.Run("raising the limit promotes", func(t *testing.T) {
		f, _, b, _, ob := seatPendingPair(t)
		f.setLimit("plan", 2)
		if v := f.memberOrder(b, ob.ID); v.SeatWaitlisted || v.PaymentURL == "" {
			t.Fatal("raised limit did not promote")
		}
	})
	t.Run("holder plus pending lowered to one", func(t *testing.T) {
		f := newSeatFixture(t)
		f.plan("plan", 2)
		f.holder("holder", "plan")
		buyer := f.member("buyer")
		o := f.created(buyer, "plan", "alipay", "buyer-order")
		f.setLimit("plan", 1)
		f.notifyOK(o.ID, "buyer-trade")
		if f.orderState(o.ID).State != "paid_review" {
			t.Fatal("payment without a seat was fulfilled")
		}
	})
	t.Run("three holders lowered to one keep their seats", func(t *testing.T) {
		f := newSeatFixture(t)
		f.plan("plan", 3)
		holders := []*User{f.holder("h1", "plan"), f.holder("h2", "plan"), f.holder("h3", "plan")}
		f.setLimit("plan", 1)
		f.view(func(s *State) {
			if n := buildPlanSeatUsage(s, time.Now().UnixMilli()).activeHolders("plan"); n != 3 {
				t.Fatalf("holders after lowering: %d", n)
			}
		})
		if w := f.order(f.member("newcomer"), "plan", "balance", "newcomer-order"); w.Code != 409 {
			t.Fatalf("newcomer admitted over the limit: %d", w.Code)
		}
		f.created(holders[0], "plan", "balance", "h1-renewal")
	})
}

func TestCommerceSeatCancelAndPaymentRace(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	owner, other := f.member("owner"), f.member("other")
	o := f.created(owner, "plan", "alipay", "cancel-order-1")
	if w := commerceTestRequest(f.mux, other, "POST", "/api/orders/"+o.ID+"/cancel", nil); w.Code != 404 {
		t.Fatalf("foreign cancel: %d", w.Code)
	}
	if w := commerceTestRequest(f.mux, owner, "POST", "/api/orders/missing/cancel", nil); w.Code != 404 {
		t.Fatalf("missing cancel: %d", w.Code)
	}
	f.update(func(s *State) error { s.Settings["maintenance"] = true; return nil })
	for i := 0; i < 2; i++ {
		w := commerceTestRequest(f.mux, owner, "POST", "/api/orders/"+o.ID+"/cancel", nil)
		var v orderView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.State != "cancelled" || v.PaymentURL != "" || v.CancelledAt == 0 {
			t.Fatalf("cancel %d during maintenance: %d %s", i, w.Code, w.Body.String())
		}
	}
	f.update(func(s *State) error { s.Settings["maintenance"] = false; return nil })
	stale := f.created(owner, "plan", "alipay", "cancel-order-2")
	f.update(func(s *State) error {
		o, _ := LoadDoc[Order](s, "orders", stale.ID)
		o.ExpiresAt = time.Now().UnixMilli() - 1
		return SaveDoc(s, "orders", o.ID, o)
	})
	if w := commerceTestRequest(f.mux, owner, "POST", "/api/orders/"+stale.ID+"/cancel", nil); w.Code != 409 || !strings.Contains(w.Body.String(), "已过期") {
		t.Fatalf("expired cancel: %d %s", w.Code, w.Body.String())
	}
	if got := f.orderState(stale.ID); got.State != "expired" || got.PaymentURL != "" {
		t.Fatalf("expired cancel did not persist expiry: %+v", got)
	}
	paid := f.created(owner, "plan", "alipay", "cancel-order-3")
	f.notifyOK(paid.ID, "paid-trade")
	if w := commerceTestRequest(f.mux, owner, "POST", "/api/orders/"+paid.ID+"/cancel", nil); w.Code != 409 {
		t.Fatalf("paid cancel: %d", w.Code)
	}
	// Cancel and a signed callback race; only two outcomes are legal.
	for i := 0; i < 6; i++ {
		racer := f.member(fmt.Sprintf("racer-%d", i))
		ro := f.created(racer, "plan", "alipay", fmt.Sprintf("race-cancel-%d", i))
		var cancelCode, notifyCode int
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cancelCode = commerceTestRequest(f.mux, racer, "POST", "/api/orders/"+ro.ID+"/cancel", nil).Code
		}()
		go func() { defer wg.Done(); notifyCode = f.notify(ro.ID, fmt.Sprintf("race-trade-%d", i)).Code }()
		wg.Wait()
		got := f.orderState(ro.ID)
		switch {
		case notifyCode != 200:
			t.Fatalf("callback failed in race: %d", notifyCode)
		case got.State == "paid" && cancelCode == 409:
		case got.State == "paid_review" && cancelCode == 200 && strings.Contains(got.ReviewReason, "取消"):
		default:
			t.Fatalf("illegal race outcome: cancel=%d order=%+v", cancelCode, got)
		}
		f.view(func(s *State) {
			if id, ok := LoadDoc[string](s, "payment_trades", fmt.Sprintf("alipay:race-trade-%d", i)); !ok || id != ro.ID {
				t.Fatal("trade dedup record missing")
			}
		})
	}
}

func TestCommerceSeatCallbackNeverFailsOnBusinessRules(t *testing.T) {
	cases := map[string]func(f *seatFixture, u *User, orderID string){
		"maintenance": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error { s.Settings["maintenance"] = true; return nil })
		},
		"account": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error { s.Users[u.ID].Status = "suspended"; return nil })
		},
		"email": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error { s.Settings["purchaseRequireVerifiedEmail"] = true; return nil })
		},
		"policy": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error {
				p, _ := LoadDoc[Plan](s, "plans", "plan")
				p.CurrentHoldersOnly = true
				return SaveDoc(s, "plans", p.ID, p)
			})
		},
		"purchase limit": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error {
				p, _ := LoadDoc[Plan](s, "plans", "plan")
				p.MaxPurchasesPerUser = 1
				if err := SaveDoc(s, "plans", p.ID, p); err != nil {
					return err
				}
				return SaveDoc(s, "orders", "earlier-paid", Order{ID: "earlier-paid", UserID: u.ID, Plan: p, State: "paid", ChannelID: "balance", PaidAt: 1})
			})
		},
		"expired": func(f *seatFixture, u *User, orderID string) {
			f.update(func(s *State) error {
				o, _ := LoadDoc[Order](s, "orders", orderID)
				o.ExpiresAt = time.Now().UnixMilli() - 1
				return SaveDoc(s, "orders", o.ID, o)
			})
		},
		"entitlement version": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error { return SaveDoc(s, "entitlement_versions", u.ID, int64(9)) })
		},
		"renewal threshold": func(f *seatFixture, u *User, _ string) {
			f.update(func(s *State) error {
				s.Users[u.ID].ExpiresAt = time.Now().Add(60 * 24 * time.Hour).UnixMilli()
				s.Users[u.ID].TrafficTotal = 100 * commerceGB
				return nil
			})
		},
		"seat": func(f *seatFixture, u *User, orderID string) {
			now := time.Now().UnixMilli()
			f.update(func(s *State) error {
				p, _ := LoadDoc[Plan](s, "plans", "plan")
				p.MaxActiveHolders = 1
				if err := SaveDoc(s, "plans", p.ID, p); err != nil {
					return err
				}
				s.Users["earlier"] = &User{ID: "earlier", Status: "active"}
				return SaveDoc(s, "orders", "earlier-pending", Order{ID: "earlier-pending", UserID: "earlier", Plan: p, AmountCents: 100, ChannelID: "alipay", State: "pending", CreatedAt: 1, ExpiresAt: now + 60000})
			})
		},
	}
	for name, breakRule := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSeatFixture(t)
			f.plan("plan", 0)
			u := f.member("rule-member")
			o := f.created(u, "plan", "alipay", "rule-order-1")
			breakRule(f, u, o.ID)
			f.notifyOK(o.ID, "rule-trade")
			got := f.orderState(o.ID)
			if got.State != "paid_review" || got.ReviewReason == "" || got.TradeNo != "rule-trade" || got.PaidAt == 0 {
				t.Fatalf("%s: %+v", name, got)
			}
			f.notifyOK(o.ID, "rule-trade")
		})
	}
	t.Run("storage failure", func(t *testing.T) {
		f := newSeatFixture(t)
		f.plan("plan", 0)
		u := f.member("storage-member")
		o := f.created(u, "plan", "alipay", "storage-order")
		if _, err := f.a.Store.db.Exec("CREATE TRIGGER seat_test_fail BEFORE UPDATE ON control_state BEGIN SELECT RAISE(ABORT, 'injected storage failure'); END"); err != nil {
			t.Fatal(err)
		}
		if w := f.notify(o.ID, "storage-trade"); w.Code == 200 || strings.Contains(w.Body.String(), "success") {
			t.Fatalf("storage failure acknowledged: %d %s", w.Code, w.Body.String())
		}
		if _, err := f.a.Store.db.Exec("DROP TRIGGER seat_test_fail"); err != nil {
			t.Fatal(err)
		}
		f.view(func(s *State) {
			got, _ := LoadDoc[Order](s, "orders", o.ID)
			if _, traded := LoadDoc[string](s, "payment_trades", "alipay:storage-trade"); traded || got.State != "pending" || got.TradeNo != "" || s.Users[u.ID].ExpiresAt != 0 {
				t.Fatalf("failed callback left partial state: %+v", got)
			}
		})
		f.notifyOK(o.ID, "storage-trade")
		if f.orderState(o.ID).State != "paid" {
			t.Fatal("gateway retry not fulfilled")
		}
	})
}

func TestCommerceSeatRateLimitsAndIdempotency(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	f.plan("free", 0)
	f.update(func(s *State) error {
		p, _ := LoadDoc[Plan](s, "plans", "free")
		p.PriceCents = 0
		return SaveDoc(s, "plans", p.ID, p)
	})
	u := f.member("limited")
	f.update(func(s *State) error {
		ch, _ := LoadDoc[PaymentChannel](s, "payment_channels", "alipay")
		ch.Enabled = false
		return SaveDoc(s, "payment_channels", ch.ID, ch)
	})
	if w := f.order(u, "plan", "alipay", "failed-create"); w.Code != 409 {
		t.Fatalf("disabled channel: %d", w.Code)
	}
	f.update(func(s *State) error {
		ch, _ := LoadDoc[PaymentChannel](s, "payment_channels", "alipay")
		ch.Enabled = true
		return SaveDoc(s, "payment_channels", ch.ID, ch)
	})
	var last orderView
	for i := 0; i < 6; i++ {
		key := fmt.Sprintf("hourly-%d", i)
		last = f.created(u, "plan", "alipay", key)
		if i == 0 {
			// A same-key retry returns the original order and does not count.
			if again := f.created(u, "plan", "alipay", key); again.ID != last.ID {
				t.Fatal("retry created a second order")
			}
		}
		if w := commerceTestRequest(f.mux, u, "POST", "/api/orders/"+last.ID+"/cancel", nil); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	if w := f.order(u, "plan", "alipay", "hourly-7"); w.Code != 429 {
		t.Fatalf("seventh online order: %d %s", w.Code, w.Body.String())
	}
	if again := f.created(u, "plan", "alipay", "hourly-5"); again.ID != last.ID || again.State != "cancelled" {
		t.Fatalf("retry of the sixth order: %+v", again)
	}
	f.created(u, "free", "alipay", "free-order")
	f.created(u, "plan", "balance", "balance-order")
	// The per-request limiter is separate: 20 requests in 10 minutes.
	burst := f.member("burst")
	codes := map[int]int{}
	for i := 0; i < 21; i++ {
		codes[f.order(burst, "missing-plan", "balance", fmt.Sprintf("burst-%02d", i)).Code]++
	}
	if codes[429] != 1 || codes[409] != 20 {
		t.Fatalf("request limiter: %v", codes)
	}
	// Card redemption is limited per user.
	redeems := map[int]int{}
	for i := 0; i < 21; i++ {
		redeems[commerceTestRequest(f.mux, burst, "POST", "/api/wallet/redeem", map[string]any{"code": "MSB-NOPE", "requestId": fmt.Sprintf("redeem-%04d", i)}).Code]++
	}
	if redeems[429] != 1 {
		t.Fatalf("redeem limiter: %v", redeems)
	}
}

func TestCommerceSeatViewsAndPaymentLinks(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 2)
	holder := f.holder("view-holder", "plan")
	buyer := f.member("view-buyer")
	waiting := f.member("view-waiting")
	first := f.created(buyer, "plan", "alipay", "view-first")
	time.Sleep(2 * time.Millisecond)
	f.setLimit("plan", 3)
	second := f.created(waiting, "plan", "alipay", "view-second")
	f.setLimit("plan", 2)
	plans := func(u *User, path string) (string, []commercePlanView) {
		w := commerceTestRequest(f.mux, u, "GET", path, nil)
		var body struct {
			Plans []commercePlanView `json:"plans"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Plans) != 1 {
			t.Fatalf("plans %s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.String(), body.Plans
	}
	raw, admin := plans(seatAdmin, "/api/admin/plans")
	if admin[0].ActiveHolders == nil || *admin[0].ActiveHolders != 1 || admin[0].ReservedSeats == nil || *admin[0].ReservedSeats != 1 || admin[0].RemainingSeats == nil || *admin[0].RemainingSeats != 0 {
		t.Fatalf("admin plan view: %s", raw)
	}
	for _, viewer := range []*User{nil, f.member("view-guestlike")} {
		raw, view := plans(viewer, "/api/plans")
		if strings.Contains(raw, "activeHolders") || strings.Contains(raw, "reservedSeats") || view[0].RemainingSeats == nil || *view[0].RemainingSeats != 0 || !view[0].SoldOut || view[0].Eligible || !strings.Contains(view[0].Reason, "名额已满") {
			t.Fatalf("new-customer plan view: %s", raw)
		}
	}
	if _, view := plans(holder, "/api/plans"); view[0].SoldOut || !view[0].Eligible {
		t.Fatalf("holder cannot renew a full plan: %+v", view[0])
	}
	// The waitlisted order hides its link in list, detail and retry.
	if v := f.memberOrder(waiting, second.ID); !v.SeatWaitlisted || v.PaymentURL != "" {
		t.Fatalf("detail: %+v", v)
	}
	list := commerceTestRequest(f.mux, waiting, "GET", "/api/orders", nil)
	if !strings.Contains(list.Body.String(), `"seatWaitlisted":true`) || strings.Contains(list.Body.String(), "paymentUrl") {
		t.Fatalf("member list: %s", list.Body.String())
	}
	if retry := f.created(waiting, "plan", "alipay", "view-second"); !retry.SeatWaitlisted || retry.PaymentURL != "" {
		t.Fatalf("retry view: %+v", retry)
	}
	adminList := commerceTestRequest(f.mux, seatAdmin, "GET", "/api/admin/orders", nil)
	if strings.Contains(adminList.Body.String(), "paymentUrl") || !strings.Contains(adminList.Body.String(), `"seatWaitlisted":true`) {
		t.Fatalf("admin list: %s", adminList.Body.String())
	}
	if v := f.memberOrder(buyer, first.ID); v.SeatWaitlisted || v.PaymentURL == "" {
		t.Fatalf("granted order lost its link: %+v", v)
	}
	if w := commerceTestRequest(f.mux, buyer, "POST", "/api/orders/"+first.ID+"/cancel", nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if v := f.memberOrder(waiting, second.ID); v.SeatWaitlisted || v.PaymentURL == "" {
		t.Fatalf("promoted order link not restored: %+v", v)
	}
	adminList = commerceTestRequest(f.mux, seatAdmin, "GET", "/api/admin/orders", nil)
	if strings.Contains(adminList.Body.String(), "paymentUrl") {
		t.Fatal("admin list exposed a payment link")
	}
}
