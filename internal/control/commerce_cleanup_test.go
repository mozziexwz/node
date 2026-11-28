package control

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// Card listing already audits every plaintext disclosure in the same
// transaction; these checks pin that behaviour down.
func TestCardListAuditedAndFailsClosed(t *testing.T) {
	f := newSeatFixture(t)
	code := "MSB-PLAINTEXT-LIST-CHECK"
	sealed, err := f.a.Seal([]byte(code))
	if err != nil {
		t.Fatal(err)
	}
	f.update(func(s *State) error {
		return SaveDoc(s, "cards", "card", BalanceCard{ID: "card", CodeHash: commerceHash(code), SealedCode: sealed, AmountCents: 100, Status: "active", CardVersion: 2, MaxUses: 1})
	})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	member := &User{ID: "member", Role: "member", Status: "active"}
	if w := commerceTestRequest(f.mux, member, "GET", "/api/admin/cards", nil); w.Code != 403 || strings.Contains(w.Body.String(), code) {
		t.Fatalf("member listed cards: %d", w.Code)
	}
	for i := 1; i <= 2; i++ {
		w := commerceTestRequest(f.mux, seatAdmin, "GET", "/api/admin/cards", nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), code) {
			t.Fatalf("admin list: %d", w.Code)
		}
		if n := f.auditCount("commerce_audit", "cards.list", ""); n != i {
			t.Fatalf("cards.list audits after %d lists: %d", i, n)
		}
	}
	if _, err := f.a.Store.db.Exec("CREATE TRIGGER cards_audit_fail BEFORE UPDATE ON control_state BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	w := commerceTestRequest(f.mux, seatAdmin, "GET", "/api/admin/cards", nil)
	if _, err := f.a.Store.db.Exec("DROP TRIGGER cards_audit_fail"); err != nil {
		t.Fatal(err)
	}
	if w.Code != 500 || strings.Contains(w.Body.String(), code) {
		t.Fatalf("failed audit disclosed codes: %d %s", w.Code, w.Body.String())
	}
	if n := f.auditCount("commerce_audit", "cards.list", ""); n != 2 {
		t.Fatalf("failed list left an audit entry: %d", n)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatal("plaintext card code reached the log")
	}
}

func TestArticleListReadFailureIs500(t *testing.T) {
	a, mux, _ := commerceTestApp(t)
	a.RegisterContent(mux)
	if err := a.Store.db.Close(); err != nil {
		t.Fatal(err)
	}
	w := commerceTestRequest(mux, &User{ID: "reader", Role: "member", Status: "active"}, "GET", "/api/articles", nil)
	var body map[string]string
	if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["error"] != "文章读取失败" {
		t.Fatalf("article read failure: %d %s", w.Code, w.Body.String())
	}
}
