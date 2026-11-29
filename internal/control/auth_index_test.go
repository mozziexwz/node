package control

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func authIndexApp(t *testing.T, dir string) (*App, http.Handler) {
	t.Helper()
	a, err := New(Config{DataDir: dir, MasterKey: strings.Repeat("34", 32), AdminEmail: "12345678@qq.com", AdminPassword: "Auth-Index-Password-901!"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	mux := http.NewServeMux()
	a.RegisterIdentity(mux)
	mux.HandleFunc("GET /api/probe-identity", func(w http.ResponseWriter, r *http.Request) {
		u, err := a.User(r)
		if err != nil {
			Fail(w, 401, err.Error())
			return
		}
		WriteJSON(w, 200, map[string]string{"id": u.ID})
	})
	return a, a.Authenticate(mux)
}

func authIndexLogin(t *testing.T, a *App, id string) string {
	t.Helper()
	token := strings.Repeat(id[:1], 40)
	if err := a.Store.Update(func(s *State) error {
		s.Users[id] = &User{ID: id, Email: id + "@qq.com", Role: "member", Status: "active"}
		newSession(s, id, token, "csrf-"+id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return token
}

func authIndexGet(handler http.Handler, token string) int {
	r := httptest.NewRequest("GET", "/api/probe-identity", nil)
	if token != "" {
		r.AddCookie(&http.Cookie{Name: "msboost_session", Value: token})
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w.Code
}

// Before this index, each authenticated request decoded the state twice
// (backup gate, then session). Now steady requests decode nothing.
func TestAuthIndexDecodesOnlyAfterWrites(t *testing.T) {
	a, handler := authIndexApp(t, t.TempDir())
	token := authIndexLogin(t, a, "reader")
	if code := authIndexGet(handler, token); code != 200 {
		t.Fatalf("first request: %d", code)
	}
	const requests = 500
	before := a.Store.Decodes()
	latencies := make([]time.Duration, 0, requests)
	for i := 0; i < requests; i++ {
		started := time.Now()
		if code := authIndexGet(handler, token); code != 200 {
			t.Fatalf("request %d: %d", i, code)
		}
		latencies = append(latencies, time.Since(started))
	}
	decoded := a.Store.Decodes() - before
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	t.Logf("auth index: %d requests, %d payload decodes (old path: %d), p95 %v", requests, decoded, 2*requests, latencies[requests*95/100])
	if decoded != 0 {
		t.Fatalf("steady requests decoded the payload %d times", decoded)
	}
	// A write is seen on the next request, with a single rebuild.
	if err := a.Store.Update(func(s *State) error { s.Users["reader"].Status = "suspended"; return nil }); err != nil {
		t.Fatal(err)
	}
	before = a.Store.Decodes()
	if code := authIndexGet(handler, token); code != 401 {
		t.Fatalf("suspended account still authenticated: %d", code)
	}
	if code := authIndexGet(handler, token); code != 401 || a.Store.Decodes()-before != 1 {
		t.Fatalf("rebuild count %d", a.Store.Decodes()-before)
	}
}

func TestAuthIndexSeesOtherProcessGateAndRevocation(t *testing.T) {
	dir := t.TempDir()
	a1, handler := authIndexApp(t, dir)
	a2, _ := authIndexApp(t, dir)
	token := authIndexLogin(t, a1, "shared")
	if code := authIndexGet(handler, token); code != 200 {
		t.Fatalf("login: %d", code)
	}
	// Another process acquires the whole-site backup gate.
	if err := a2.Store.transactionWithBackupPause(true, true, func(s *State) error {
		return SaveDoc(s, backupPauseCollection, "default", backupPauseGate{Version: 1, TokenHash: tokenHash("auth-index-gate-token-0123456789"), AcquiredAt: time.Now().UnixMilli()})
	}); err != nil {
		t.Fatal(err)
	}
	if code := authIndexGet(handler, token); code != 503 {
		t.Fatalf("gate from another process not seen: %d", code)
	}
	if code := authIndexGet(handler, ""); code != 503 {
		t.Fatalf("anonymous API bypassed the gate: %d", code)
	}
	if err := a2.Store.transactionWithBackupPause(true, true, func(s *State) error { DeleteDoc(s, backupPauseCollection, "default"); return nil }); err != nil {
		t.Fatal(err)
	}
	if code := authIndexGet(handler, token); code != 200 {
		t.Fatalf("released gate still blocks: %d", code)
	}
	// Another process revokes the session.
	if err := a2.Store.Update(func(s *State) error { revokeSessions(s, "shared"); return nil }); err != nil {
		t.Fatal(err)
	}
	if code := authIndexGet(handler, token); code != 401 {
		t.Fatalf("revoked session still accepted: %d", code)
	}
}

func TestAuthIndexConcurrentReadsAndPrivateSnapshots(t *testing.T) {
	a, handler := authIndexApp(t, t.TempDir())
	token := authIndexLogin(t, a, "parallel")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				if code := authIndexGet(handler, token); code != 200 {
					t.Errorf("concurrent request: %d", code)
					return
				}
				if i == 0 && j%10 == 0 {
					_ = a.Store.Update(func(s *State) error { s.Settings["marker"] = j; return nil })
				}
			}
		}(i)
	}
	wg.Wait()
	// A preview that edits its own View snapshot (as the relay reconnect
	// preview does) never changes what later reads see.
	if err := a.Store.Update(func(s *State) error {
		return SaveDoc(s, "routes", "preview-route", Route{ID: "preview-route", Enabled: true})
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.View(func(s *State) error {
		route, _ := LoadDoc[Route](s, "routes", "preview-route")
		route.Enabled = false
		return SaveDoc(s, "routes", route.ID, route)
	}); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.View(func(s *State) error {
		if route, _ := LoadDoc[Route](s, "routes", "preview-route"); !route.Enabled {
			t.Fatal("a view's private edit leaked")
		}
		return nil
	})
	if code := authIndexGet(handler, token); code != 200 {
		t.Fatal("index changed by a private snapshot edit")
	}
}

func TestHousekeepingCleansOnlyExpiredEmailChallenges(t *testing.T) {
	a, _ := authIndexApp(t, t.TempDir())
	now := time.Now()
	old := now.Add(-40 * 24 * time.Hour).UnixMilli()
	if err := a.Store.Update(func(s *State) error {
		for id, expires := range map[string]int64{"expired-long": now.Add(-2 * time.Hour).UnixMilli(), "expired-recent": now.Add(-30 * time.Minute).UnixMilli(), "valid": now.Add(10 * time.Minute).UnixMilli()} {
			if err := SaveDoc(s, "email_challenges", id, emailChallenge{ID: id, Email: "1@qq.com", ExpiresAt: expires}); err != nil {
				return err
			}
		}
		// Collections the generic cleanup must never touch, however old.
		for i := 0; i < 2100; i++ {
			key := "old-" + strconv.Itoa(i)
			_ = SaveDoc(s, "relay_v2_command_history", key, map[string]any{"createdAt": old})
			if i < 210 {
				_ = SaveDoc(s, "relay_v2_retired_instances", key, map[string]any{"agentId": "same-node", "retiredAt": old})
			}
			if i < 200 {
				_ = SaveDoc(s, "tasks", key, Task{ID: key, State: "succeeded", UpdatedAt: old})
				_ = SaveDoc(s, "task_idempotency", key, taskIdempotency{TaskID: key})
				_ = SaveDoc(s, "cleanup_consumed", key, taskIdempotency{TaskID: key})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.cleanupEmailChallenges(now); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.View(func(s *State) error {
		if _, ok := s.Docs["email_challenges"]["expired-long"]; ok {
			t.Fatal("expired challenge kept")
		}
		for _, keep := range []string{"expired-recent", "valid"} {
			if _, ok := s.Docs["email_challenges"][keep]; !ok {
				t.Fatalf("%s removed", keep)
			}
		}
		for collection, want := range map[string]int{"relay_v2_command_history": 2100, "relay_v2_retired_instances": 210, "tasks": 200, "task_idempotency": 200, "cleanup_consumed": 200} {
			if got := len(s.Docs[collection]); got != want {
				t.Fatalf("%s: %d, want %d", collection, got, want)
			}
		}
		return nil
	})
}

// benchmarkAuthState gives the payload a realistic size: 2000 members with
// sessions and 6000 orders.
func benchmarkAuthState(b *testing.B) (*App, http.Handler, string) {
	b.Helper()
	a, err := New(Config{DataDir: b.TempDir(), MasterKey: strings.Repeat("34", 32), AdminEmail: "12345678@qq.com", AdminPassword: "Auth-Index-Password-901!"})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { a.Close() })
	token := strings.Repeat("b", 40)
	if err := a.Store.Update(func(s *State) error {
		for i := 0; i < 2000; i++ {
			id := "member-" + strconv.Itoa(i)
			s.Users[id] = &User{ID: id, Email: id + "@qq.com", Role: "member", Status: "active"}
			newSession(s, id, strings.Repeat(strconv.Itoa(i%10), 40)+strconv.Itoa(i), "csrf")
		}
		for i := 0; i < 6000; i++ {
			id := "order-" + strconv.Itoa(i)
			if err := SaveDoc(s, "orders", id, Order{ID: id, UserID: "member-1", State: "paid", Plan: Plan{ID: "plan", Name: "benchmark"}}); err != nil {
				return err
			}
		}
		newSession(s, "member-1", token, "csrf")
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/probe-identity", func(w http.ResponseWriter, r *http.Request) {
		if _, err := a.User(r); err != nil {
			Fail(w, 401, err.Error())
			return
		}
		w.WriteHeader(204)
	})
	return a, a.Authenticate(mux), token
}

// BenchmarkAuthLegacyPath replays the previous per-request work: one View for
// the gate and one for the session.
func BenchmarkAuthLegacyPath(b *testing.B) {
	a, _, token := benchmarkAuthState(b)
	hash := tokenHash(token)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = a.Store.View(func(s *State) error { _ = backupPauseGatePresent(s); return nil })
		_ = a.Store.View(func(s *State) error { _ = s.Users[s.Sessions[hash].UserID]; return nil })
	}
}

func BenchmarkAuthIndexPath(b *testing.B) {
	_, handler, token := benchmarkAuthState(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if authIndexGet(handler, token) != 204 {
			b.Fatal("request failed")
		}
	}
}
