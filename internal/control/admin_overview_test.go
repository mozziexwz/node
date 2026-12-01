package control

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

var overviewAdmin = &User{ID: "overview-admin", Role: "admin", Status: "active"}

func overviewFixture(t *testing.T) (*App, *seatFixture) {
	t.Helper()
	f := newSeatFixture(t)
	f.a.RegisterContent(f.mux)
	f.update(func(s *State) error {
		s.Users[overviewAdmin.ID] = &User{ID: overviewAdmin.ID, Email: "88888888@qq.com", Role: "admin", Status: "active"}
		return nil
	})
	return f.a, f
}

func TestAdminAuditFiltersAndActorEmail(t *testing.T) {
	a, f := overviewFixture(t)
	f.update(func(s *State) error {
		if err := identityAudit(s, overviewAdmin.ID, "user.save", "member-1", "调整"); err != nil {
			return err
		}
		if err := commerceAuditNote(s, overviewAdmin.ID, "order.resolve.credit_wallet", "order-9", "转入"); err != nil {
			return err
		}
		contentAudit(s, overviewAdmin.ID, "article.delete", "article-3")
		return nil
	})
	get := func(query string) (int, map[string]any) {
		w := commerceTestRequest(f.mux, overviewAdmin, "GET", "/api/admin/audit?"+query, nil)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	code, all := get("")
	if code != 200 || all["total"].(float64) < 3 {
		t.Fatalf("all: %d %v", code, all)
	}
	for source, action := range map[string]string{"identity": "user.save", "commerce": "order.resolve.credit_wallet", "content": "article.delete"} {
		_, body := get("source=" + source)
		events := body["events"].([]any)
		for _, raw := range events {
			event := raw.(map[string]any)
			if event["source"] != source {
				t.Fatalf("%s returned %v", source, event)
			}
		}
		found := false
		for _, raw := range events {
			event := raw.(map[string]any)
			found = found || event["action"] == action && event["actorEmail"] == "88888888@qq.com"
		}
		if !found {
			t.Fatalf("%s lacks %s with actor email: %v", source, action, events)
		}
	}
	_, byEmail := get("q=88888888")
	_, byObject := get("q=ORDER-9")
	if byEmail["total"].(float64) < 3 || byObject["total"].(float64) != 1 {
		t.Fatalf("query filters: %v / %v", byEmail["total"], byObject["total"])
	}
	if code, _ := get("source=payments"); code != 400 {
		t.Fatalf("unknown source: %d", code)
	}
	_ = a
}

func TestAdminOverviewOperatingFigures(t *testing.T) {
	a, f := overviewFixture(t)
	now := time.Now()
	lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Add(-time.Hour).UnixMilli()
	f.update(func(s *State) error {
		s.Users["valid"] = &User{ID: "valid", Role: "member", Status: "active", ExpiresAt: now.Add(time.Hour).UnixMilli()}
		s.Users["lapsed"] = &User{ID: "lapsed", Role: "member", Status: "active", ExpiresAt: now.Add(-time.Hour).UnixMilli()}
		orders := []Order{
			{ID: "this-month", UserID: "valid", State: "paid", AmountCents: 1200, PaidAt: now.UnixMilli()},
			{ID: "last-month", UserID: "valid", State: "paid", AmountCents: 500, PaidAt: lastMonth},
			{ID: "review", UserID: "valid", State: "paid_review", AmountCents: 100, PaidAt: now.UnixMilli()},
			{ID: "locked", UserID: "valid", State: "refund_pending", AmountCents: 100, PaidAt: now.UnixMilli()},
			{ID: "refunded", UserID: "valid", State: "refunded", AmountCents: 900, PaidAt: now.UnixMilli()},
		}
		for _, o := range orders {
			if err := SaveDoc(s, "orders", o.ID, o); err != nil {
				return err
			}
		}
		if err := recordPaymentConflict(s, "alipay", "t-1", "missing", 100, "", "order_missing", now.UnixMilli()); err != nil {
			return err
		}
		for _, ticket := range []Ticket{
			{ID: "open", UserID: "valid", Status: "open", Replies: []TicketReply{{ID: "r1", Author: "valid", Body: "求助", CreatedAt: now.UnixMilli()}}, LastReplyRole: "member", LastReplyAt: now.UnixMilli(), ReplyCount: 1},
			{ID: "closed", UserID: "valid", Status: "closed"},
		} {
			if err := SaveDoc(s, "tickets", ticket.ID, ticket); err != nil {
				return err
			}
		}
		_ = SaveDoc(s, "relay_agents", "on", RelayAgent{ID: "on", LastSeen: now.UnixMilli()})
		_ = SaveDoc(s, "relay_agents", "off", RelayAgent{ID: "off"})
		_ = SaveDoc(s, "executors", "exec", ExecutorRecord{ID: "exec", Status: "active", LastSeenAt: now.UnixMilli()})
		return nil
	})
	a.refreshCapacity(context.Background())
	w := commerceTestRequest(f.mux, overviewAdmin, "GET", "/api/admin/overview", nil)
	var out map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("overview: %d %s", w.Code, w.Body.String())
	}
	want := map[string]float64{"activeMembers": 1, "paidReviewOrders": 1, "refundPendingOrders": 1, "openPaymentConflicts": 1, "monthPaidOrders": 1, "monthPaidCents": 1200, "openTickets": 1, "unreadTickets": 1, "onlineAgents": 1, "totalAgents": 2, "onlineExecutors": 1}
	for key, value := range want {
		if out[key] != value {
			t.Fatalf("%s = %v, want %v (%s)", key, out[key], value, w.Body.String())
		}
	}
	if out["backupStatus"] != "normal" || out["backupEstimatedAt"] == nil || out["users"] == nil {
		t.Fatalf("capacity or older fields missing: %s", w.Body.String())
	}
}

func TestAdminCapacityAlertTiers(t *testing.T) {
	a, f := overviewFixture(t)
	sealed, _ := a.Seal([]byte("mail-secret"))
	f.update(func(s *State) error {
		s.Settings["smtp"] = true
		s.Settings["smtpConfig"] = SMTPConfig{Host: "smtp.example.com", Port: 465, Sender: "12345678@qq.com", Name: "MSBOOST", Encryption: "tls", Secret: sealed, TestedAt: time.Now().UnixMilli()}
		return nil
	})
	var mu sync.Mutex
	subjects := []string{}
	a.mailSender = func(_ context.Context, _ SMTPConfig, _, _ string, m EmailMessage) error {
		mu.Lock()
		defer mu.Unlock()
		subjects = append(subjects, m.TextBody)
		return nil
	}
	admins := 0
	f.view(func(s *State) {
		for _, u := range s.Users {
			if u.Role == "admin" && u.Status == "active" {
				admins++
			}
		}
	})
	sent := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(subjects)
	}
	ctx := context.Background()
	a.capacityAlert(ctx, 73<<20, "warning")
	if sent() != admins {
		t.Fatalf("first warning: %d mails", sent())
	}
	a.capacityAlert(ctx, 74<<20, "warning")
	if sent() != admins {
		t.Fatal("warning repeated")
	}
	a.capacityAlert(ctx, 91<<20, "warning")
	if sent() != 2*admins || !strings.Contains(subjects[len(subjects)-1], "硬上限的 90%") {
		t.Fatalf("second tier: %d", sent())
	}
	a.capacityAlert(ctx, 70<<20, "normal")
	a.capacityAlert(ctx, 91<<20, "warning")
	if sent() != 2*admins {
		t.Fatal("hovering above the reset threshold re-sent mail")
	}
	a.capacityAlert(ctx, 60<<20, "normal")
	a.capacityAlert(ctx, 73<<20, "warning")
	if sent() != 3*admins {
		t.Fatalf("after reset: %d", sent())
	}
	f.view(func(s *State) {
		logged := 0
		for _, raw := range s.Docs[emailLogCollection] {
			if strings.Contains(string(raw), capacityAlertKind) {
				logged++
			}
		}
		if logged != 3*admins {
			t.Fatalf("capacity mails logged: %d", logged)
		}
	})
}

func TestAdminSlowTransactionsAreLogged(t *testing.T) {
	a, _ := overviewFixture(t)
	var logs strings.Builder
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logs.Write(p)
	}), nil)))
	defer slog.SetDefault(previous)
	_ = a.Store.Update(func(s *State) error { time.Sleep(250 * time.Millisecond); s.Settings["slow"] = true; return nil })
	_ = a.Store.Update(func(s *State) error { s.Settings["fast"] = true; return nil })
	mu.Lock()
	defer mu.Unlock()
	if strings.Count(logs.String(), "slow store transaction") != 1 {
		t.Fatalf("slow transaction log: %q", logs.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A capacity warning reached while mail is not configured is not recorded as
// sent: it goes out once SMTP is ready instead of being suppressed for good.
func TestCapacityAlertWaitsForMail(t *testing.T) {
	a, f := overviewFixture(t)
	var mu sync.Mutex
	sent := 0
	a.mailSender = func(context.Context, SMTPConfig, string, string, EmailMessage) error {
		mu.Lock()
		defer mu.Unlock()
		sent++
		return nil
	}
	ctx := context.Background()
	a.capacityAlert(ctx, 73<<20, "warning")
	f.view(func(s *State) {
		if state, _ := LoadDoc[capacityAlertState](s, "capacity_alert", "default"); state.Tier != 0 {
			t.Fatal("tier recorded while no mail could be sent")
		}
	})
	sealed, _ := a.Seal([]byte("mail-secret"))
	f.update(func(s *State) error {
		s.Settings["smtp"] = true
		s.Settings["smtpConfig"] = SMTPConfig{Host: "smtp.example.com", Port: 465, Sender: "12345678@qq.com", Name: "MSBOOST", Encryption: "tls", Secret: sealed, TestedAt: time.Now().UnixMilli()}
		return nil
	})
	a.capacityAlert(ctx, 73<<20, "warning")
	mu.Lock()
	defer mu.Unlock()
	if sent == 0 {
		t.Fatal("warning never sent after SMTP became ready")
	}
}
