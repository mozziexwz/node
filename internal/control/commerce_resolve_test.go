package control

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// reviewOrder creates an online order and settles a late payment for it,
// leaving it in paid_review with a recorded PaidAt and trade number.
func (f *seatFixture) reviewOrder(u *User, planID, key, trade string) Order {
	f.t.Helper()
	o := f.created(u, planID, "alipay", key)
	f.update(func(s *State) error {
		stored, _ := LoadDoc[Order](s, "orders", o.ID)
		stored.ExpiresAt = time.Now().UnixMilli() - 1
		return SaveDoc(s, "orders", stored.ID, stored)
	})
	f.notifyOK(o.ID, trade)
	got := f.orderState(o.ID)
	if got.State != "paid_review" || got.PaidAt == 0 {
		f.t.Fatalf("fixture order not in review: %+v", got)
	}
	return got
}

func (f *seatFixture) resolve(admin *User, id string, body map[string]any) *httptest.ResponseRecorder {
	return commerceTestRequest(f.mux, admin, "POST", "/api/admin/orders/"+id+"/resolve", body)
}

func (f *seatFixture) auditCount(collection, action, object string) int {
	n := 0
	f.view(func(s *State) {
		for _, entry := range ListDocs[map[string]any](s, collection) {
			if entry["action"] == action && (object == "" || entry["objectId"] == object) {
				n++
			}
		}
	})
	return n
}

func TestOrderResolveFulfillKeepsPaidAtAndReplays(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("resolve-member")
	o := f.reviewOrder(u, "plan", "resolve-order-1", "resolve-trade-1")
	time.Sleep(2 * time.Millisecond)
	w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "fulfill", "note": "核对后补发"})
	if w.Code != 200 {
		t.Fatalf("fulfill: %d %s", w.Code, w.Body.String())
	}
	got := f.orderState(o.ID)
	if got.State != "paid" || got.Resolution != "fulfilled" || got.PaidAt != o.PaidAt || got.ResolvedAt <= o.PaidAt || got.ResolvedBy != seatAdmin.ID || got.ReviewReason == "" || got.TradeNo != o.TradeNo {
		t.Fatalf("fulfilled order: %+v", got)
	}
	f.view(func(s *State) {
		if s.Users[u.ID].PlanID != "plan" || s.Users[u.ID].ExpiresAt < got.ResolvedAt+commerceDay-1000 {
			t.Fatalf("entitlement not granted from resolution time: %+v", s.Users[u.ID])
		}
	})
	if f.auditCount("commerce_audit", "order.resolve.fulfill", o.ID) != 1 {
		t.Fatal("fulfill audit missing")
	}
	f.notifyOK(o.ID, o.TradeNo)
	if again := f.orderState(o.ID); again.State != "paid" || again.PaidAt != o.PaidAt || again.ResolvedAt != got.ResolvedAt {
		t.Fatalf("replay changed a resolved order: %+v", again)
	}
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "fulfill", "note": "再次补发"}); w.Code != 409 {
		t.Fatalf("second fulfill: %d", w.Code)
	}
	// Member views never show who resolved it or the internal note.
	member := commerceTestRequest(f.mux, u, "GET", "/api/orders/"+o.ID, nil).Body.String()
	for _, field := range []string{"resolvedBy", "resolutionNote", "refundReference", "refundLockedBy", "refundLockedAt"} {
		if strings.Contains(member, field) {
			t.Fatalf("member view exposes %s: %s", field, member)
		}
	}
	if !strings.Contains(member, `"resolution":"fulfilled"`) {
		t.Fatalf("member view lost the resolution: %s", member)
	}
}

func TestOrderResolveCreditWallet(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("wallet-member")
	o := f.reviewOrder(u, "plan", "wallet-order-1", "wallet-trade-1")
	var before int64
	f.view(func(s *State) { before = s.Users[u.ID].BalanceCents })
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "credit_wallet", "note": "转入枫叶"}); w.Code != 200 {
		t.Fatalf("credit: %d %s", w.Code, w.Body.String())
	}
	f.view(func(s *State) {
		if s.Users[u.ID].BalanceCents != before+o.AmountCents {
			t.Fatalf("balance %d", s.Users[u.ID].BalanceCents)
		}
		found := 0
		for _, e := range ListDocs[LedgerEntry](s, "ledger") {
			if e.Kind == "refund_wallet" && e.Reference == o.ID && e.AmountCents == o.AmountCents && e.Reason == "异常付款转入枫叶" {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("refund_wallet entries: %d", found)
		}
	})
	got := f.orderState(o.ID)
	if got.State != "refunded" || got.Resolution != "credited_wallet" || got.PaidAt != o.PaidAt {
		t.Fatalf("credited order: %+v", got)
	}
	f.notifyOK(o.ID, o.TradeNo)
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "credit_wallet", "note": "再次转入"}); w.Code != 409 {
		t.Fatalf("double credit: %d", w.Code)
	}
	wallet := commerceTestRequest(f.mux, u, "GET", "/api/wallet", nil).Body.String()
	if !strings.Contains(wallet, "异常付款转入枫叶") {
		t.Fatalf("wallet summary: %s", wallet)
	}
}

func TestOrderResolveTwoPhaseOfflineRefund(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("refund-member")
	o := f.reviewOrder(u, "plan", "refund-order-1", "refund-trade-1")
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "start_offline_refund", "note": "准备线下退款"}); w.Code != 200 {
		t.Fatalf("lock: %d %s", w.Code, w.Body.String())
	}
	locked := f.orderState(o.ID)
	if locked.State != "refund_pending" || locked.RefundLockedAt == 0 || locked.RefundLockedBy != seatAdmin.ID {
		t.Fatalf("lock state: %+v", locked)
	}
	for _, action := range []string{"credit_wallet", "fulfill", "start_offline_refund"} {
		if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": action, "note": "锁定期间尝试"}); w.Code != 409 {
			t.Fatalf("%s while locked: %d", action, w.Code)
		}
	}
	f.notifyOK(o.ID, o.TradeNo)
	if f.orderState(o.ID).State != "refund_pending" {
		t.Fatal("replay changed a locked order")
	}
	for _, ref := range []any{nil, "abc", strings.Repeat("x", 129)} {
		body := map[string]any{"action": "complete_offline_refund", "note": "已退款"}
		if ref != nil {
			body["refundReference"] = ref
		}
		if w := f.resolve(seatAdmin, o.ID, body); w.Code != 400 {
			t.Fatalf("reference %v: %d", ref, w.Code)
		}
	}
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "complete_offline_refund", "note": "已退款", "refundReference": "  RF-20261129-001  "}); w.Code != 200 {
		t.Fatalf("complete: %d %s", w.Code, w.Body.String())
	}
	done := f.orderState(o.ID)
	if done.State != "refunded" || done.Resolution != "refunded_offline" || done.RefundReference != "RF-20261129-001" || done.TradeNo != o.TradeNo || done.PaidAt != o.PaidAt {
		t.Fatalf("refunded order: %+v", done)
	}
	f.notifyOK(o.ID, o.TradeNo)
	if f.auditCount("commerce_audit", "order.resolve.complete_offline_refund", o.ID) != 1 {
		t.Fatal("refund audit missing")
	}
	// reopen_review returns a lock that never reached the gateway.
	second := f.reviewOrder(u, "plan", "refund-order-2", "refund-trade-2")
	f.resolve(seatAdmin, second.ID, map[string]any{"action": "start_offline_refund", "note": "准备线下退款"})
	if w := f.resolve(seatAdmin, second.ID, map[string]any{"action": "reopen_review", "note": "核实未发起退款"}); w.Code != 200 {
		t.Fatalf("reopen: %d %s", w.Code, w.Body.String())
	}
	reopened := f.orderState(second.ID)
	if reopened.State != "paid_review" || reopened.RefundLockedAt != 0 || reopened.RefundLockedBy != "" || reopened.ReviewReason != second.ReviewReason || reopened.PaidAt != second.PaidAt {
		t.Fatalf("reopened order: %+v", reopened)
	}
	if w := f.resolve(seatAdmin, second.ID, map[string]any{"action": "credit_wallet", "note": "改为转入枫叶"}); w.Code != 200 {
		t.Fatalf("credit after reopen: %d", w.Code)
	}
}

func TestOrderResolveConcurrentAdminsOneWins(t *testing.T) {
	other := &User{ID: "second-admin", Role: "admin", Status: "active"}
	pairs := [][2]string{{"start_offline_refund", "credit_wallet"}, {"start_offline_refund", "fulfill"}, {"credit_wallet", "credit_wallet"}, {"fulfill", "credit_wallet"}}
	for _, pair := range pairs {
		t.Run(pair[0]+"+"+pair[1], func(t *testing.T) {
			f := newSeatFixture(t)
			f.plan("plan", 0)
			u := f.member("race-member")
			o := f.reviewOrder(u, "plan", "race-order-1", "race-trade-1")
			codes := make([]int, 2)
			var wg sync.WaitGroup
			for i, admin := range []*User{seatAdmin, other} {
				wg.Add(1)
				go func(i int, admin *User) {
					defer wg.Done()
					codes[i] = f.resolve(admin, o.ID, map[string]any{"action": pair[i], "note": "并发处置"}).Code
				}(i, admin)
			}
			wg.Wait()
			if !(codes[0] == 200 && codes[1] == 409 || codes[0] == 409 && codes[1] == 200) {
				t.Fatalf("codes %v", codes)
			}
			f.view(func(s *State) {
				credits := 0
				for _, e := range ListDocs[LedgerEntry](s, "ledger") {
					if e.Kind == "refund_wallet" {
						credits++
					}
				}
				got, _ := LoadDoc[Order](s, "orders", o.ID)
				if credits > 1 || got.State == "paid" && credits != 0 || got.State == "refund_pending" && credits != 0 {
					t.Fatalf("double settlement: state %s credits %d", got.State, credits)
				}
			})
		})
	}
}

func TestOrderResolveForceSeatsAndSwitchedPlan(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 1)
	f.plan("other", 0)
	u := f.member("force-member")
	o := f.reviewOrder(u, "plan", "force-order-1", "force-trade-1")
	f.holder("seat-taker", "plan")
	var view struct {
		Orders []orderView `json:"orders"`
	}
	raw := commerceTestRequest(f.mux, seatAdmin, "GET", "/api/admin/orders", nil)
	if err := json.Unmarshal(raw.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	for _, row := range view.Orders {
		if row.ID == o.ID && (row.ResolveCheck == nil || !row.ResolveCheck.Fulfillable || !row.ResolveCheck.SeatShortage || row.ResolveCheck.ActiveHolders != 1 || row.ResolveCheck.MaxActiveHolders != 1) {
			t.Fatalf("resolve check: %+v", row.ResolveCheck)
		}
	}
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "fulfill", "note": "补发"}); w.Code != 409 || !strings.Contains(w.Body.String(), "名额已满") {
		t.Fatalf("fulfill without seat: %d %s", w.Code, w.Body.String())
	}
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "credit_wallet", "note": "转入", "forceExceedSeats": true}); w.Code != 400 {
		t.Fatalf("force on another action: %d", w.Code)
	}
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "fulfill", "note": "补偿超额", "forceExceedSeats": true}); w.Code != 200 {
		t.Fatalf("forced fulfill: %d %s", w.Code, w.Body.String())
	}
	if f.auditCount("commerce_audit", "order.resolve.fulfill.force_exceed_seats", o.ID) != 1 {
		t.Fatal("force audit missing")
	}
	// A member who switched plans after paying can only be refunded, even
	// when the administrator chooses to override seats.
	switched := f.member("switch-member")
	old := f.reviewOrder(switched, "other", "switch-order-1", "switch-trade-1")
	f.created(switched, "other", "balance", "switch-balance-1")
	if w := f.resolve(seatAdmin, old.ID, map[string]any{"action": "fulfill", "note": "补发", "forceExceedSeats": true}); w.Code != 409 || !strings.Contains(w.Body.String(), "权益已变更") {
		t.Fatalf("switched plan fulfill: %d %s", w.Code, w.Body.String())
	}
}

func TestOrderResolveInactiveUserAndMaintenance(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("inactive-member")
	o := f.reviewOrder(u, "plan", "inactive-order-1", "inactive-trade-1")
	f.update(func(s *State) error { s.Users[u.ID].Status = "suspended"; return nil })
	for _, action := range []string{"fulfill", "credit_wallet"} {
		if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": action, "note": "停用账号"}); w.Code != 409 {
			t.Fatalf("%s for suspended user: %d", action, w.Code)
		}
	}
	f.update(func(s *State) error { s.Settings["maintenance"] = true; return nil })
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "start_offline_refund", "note": "维护期间锁定"}); w.Code != 200 {
		t.Fatalf("lock during maintenance: %d %s", w.Code, w.Body.String())
	}
	f.update(func(s *State) error { s.Users[u.ID].Status = "active"; return nil })
	second := Order{}
	f.update(func(s *State) error {
		s.Settings["maintenance"] = false
		return nil
	})
	second = f.reviewOrder(u, "plan", "inactive-order-2", "inactive-trade-2")
	f.update(func(s *State) error { s.Settings["maintenance"] = true; return nil })
	if w := f.resolve(seatAdmin, second.ID, map[string]any{"action": "fulfill", "note": "维护期间补发"}); w.Code != 409 || !strings.Contains(w.Body.String(), "维护") {
		t.Fatalf("fulfill during maintenance: %d %s", w.Code, w.Body.String())
	}
	if w := f.resolve(seatAdmin, second.ID, map[string]any{"action": "credit_wallet", "note": "维护期间转入"}); w.Code != 200 {
		t.Fatalf("credit during maintenance: %d %s", w.Code, w.Body.String())
	}
	// A deleted user's order can still be locked and refunded offline.
	f.update(func(s *State) error { s.Settings["maintenance"] = false; return nil })
	gone := f.member("gone-member")
	g := f.reviewOrder(gone, "plan", "gone-order-1", "gone-trade-1")
	f.update(func(s *State) error { delete(s.Users, gone.ID); return nil })
	if w := f.resolve(seatAdmin, g.ID, map[string]any{"action": "credit_wallet", "note": "已删账号"}); w.Code != 409 {
		t.Fatalf("credit to deleted user: %d", w.Code)
	}
	if w := f.resolve(seatAdmin, g.ID, map[string]any{"action": "start_offline_refund", "note": "已删账号退款"}); w.Code != 200 {
		t.Fatalf("lock for deleted user: %d", w.Code)
	}
}

func TestOrderResolveValidationAndRollback(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("validate-member")
	o := f.reviewOrder(u, "plan", "validate-order-1", "validate-trade-1")
	member := &User{ID: u.ID, Role: "member", Status: "active"}
	if w := f.resolve(nil, o.ID, map[string]any{"action": "fulfill", "note": "补发"}); w.Code != 401 {
		t.Fatalf("anonymous: %d", w.Code)
	}
	if w := f.resolve(member, o.ID, map[string]any{"action": "fulfill", "note": "补发"}); w.Code != 403 {
		t.Fatalf("member: %d", w.Code)
	}
	for _, body := range []map[string]any{
		{"action": "fulfill", "note": "x"},
		{"action": "fulfill", "note": strings.Repeat("长", 201)},
		{"action": "unknown", "note": "补发"},
		{"action": "credit_wallet", "note": "转入", "refundReference": "RF-0001"},
		{"action": "fulfill", "note": "补发", "extra": true},
	} {
		if w := f.resolve(seatAdmin, o.ID, body); w.Code != 400 {
			t.Fatalf("%v: %d", body, w.Code)
		}
	}
	if w := f.resolve(seatAdmin, "missing-order", map[string]any{"action": "fulfill", "note": "补发"}); w.Code != 404 {
		t.Fatalf("missing: %d", w.Code)
	}
	if _, err := f.a.Store.db.Exec("CREATE TRIGGER resolve_test_fail BEFORE UPDATE ON control_state BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	if w := f.resolve(seatAdmin, o.ID, map[string]any{"action": "credit_wallet", "note": "转入"}); w.Code != 500 {
		t.Fatalf("storage failure: %d", w.Code)
	}
	if _, err := f.a.Store.db.Exec("DROP TRIGGER resolve_test_fail"); err != nil {
		t.Fatal(err)
	}
	if got := f.orderState(o.ID); got.State != "paid_review" || f.auditCount("commerce_audit", "order.resolve.credit_wallet", o.ID) != 0 {
		t.Fatalf("failed resolution left changes: %+v", got)
	}
	// Admin orders: 401 for anonymous, 403 for a member.
	if w := commerceTestRequest(f.mux, nil, "GET", "/api/admin/orders", nil); w.Code != 401 {
		t.Fatalf("anonymous admin orders: %d", w.Code)
	}
	if w := commerceTestRequest(f.mux, member, "GET", "/api/admin/orders", nil); w.Code != 403 {
		t.Fatalf("member admin orders: %d", w.Code)
	}
}

// Granting an entitlement by hand, either by fulfilling a reviewed payment or
// by editing the account, cancels the member's other open online order: it
// was priced and seated against the entitlement just replaced, and paying it
// later would stack on top while holding a second seat.
func TestManualEntitlementCancelsOpenOnlineOrders(t *testing.T) {
	f := newSeatFixture(t)
	f.plan("plan", 0)
	u := f.member("manual-member")
	reviewed := f.reviewOrder(u, "plan", "manual-review", "manual-trade")
	open := f.created(u, "plan", "alipay", "manual-open")
	if open.State != "pending" || open.PaymentURL == "" {
		t.Fatalf("fixture open order: %+v", open)
	}
	if w := f.resolve(seatAdmin, reviewed.ID, map[string]any{"action": "fulfill", "note": "核对后补发"}); w.Code != 200 {
		t.Fatalf("fulfill: %d %s", w.Code, w.Body.String())
	}
	if o := f.orderState(open.ID); o.State != "cancelled" || o.PaymentURL != "" || o.CancelledAt == 0 {
		t.Fatalf("fulfil kept the open online order: %+v", o)
	}
	again := f.created(u, "plan", "alipay", "manual-open-2")
	var expires int64
	f.view(func(s *State) { expires = s.Users[u.ID].ExpiresAt })
	if w := f.patchUser(u.ID, map[string]any{"expiresAt": expires + commerceDay}); w.Code != 200 {
		t.Fatalf("extend: %d %s", w.Code, w.Body.String())
	}
	if o := f.orderState(again.ID); o.State != "cancelled" || o.PaymentURL != "" {
		t.Fatalf("entitlement edit kept the open online order: %+v", o)
	}
}
