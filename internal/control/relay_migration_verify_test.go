package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

func (h *hopFixture) verifyMigration(t *testing.T, dst, code string, during func()) {
	t.Helper()
	called := false
	h.app.verifyRule(context.Background(), dst, func(_ context.Context, _ string, _ []byte, _ executor.VerifyOptions) (executor.VerifyReport, error) {
		called = true
		if during != nil {
			during()
		}
		return verifyReport(code), nil
	})
	if !called {
		t.Fatal("scheduled probe did not run")
	}
}

func (h *hopFixture) verifyAction(t *testing.T, key, action string) {
	t.Helper()
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/user-rules/"+h.rule(t, key).ID+"/verify", map[string]any{"action": action, "reason": "approved"})
	if w.Code != 200 {
		t.Fatalf("%s: %d %s", action, w.Code, w.Body)
	}
}

func TestRelayPublicRuleOmitsInternalProof(t *testing.T) {
	rule := UserRule{Verify: &RuleVerify{PassedConfig: "internal", RequestGeneration: 1}}
	if v := relayPublicRule(rule).Verify; v == nil || v.PassedConfig != "" || v.RequestGeneration != 0 || rule.Verify.PassedConfig == "" {
		t.Fatal("internal verification proof exposed or modified")
	}
}

func TestRelayCrossRouteLatestProbe(t *testing.T) {
	for _, code := range []string{executor.VerifyEntryUnreachable, executor.VerifyTunnelFailed, executor.VerifyTargetDown, executor.VerifyUnavailable} {
		t.Run(code, func(t *testing.T) {
			h, key := migrationFixture(t, 4)
			setDonation(t, h.relayV2Fixture, "enforce")
			body := h.crossBatch(t)
			dst := h.user.ID + ":b"
			h.verifyMigration(t, dst, executor.VerifyOK, nil)
			h.settle(t)
			grace := h.rule(t, key).SourceGraceUntil
			if grace == 0 || len(h.migrateRules(t, "route", body).Ready) != 1 {
				t.Fatal("first success did not start grace")
			}
			h.verifyAction(t, dst, "recheck")
			if len(h.migrateRules(t, "route", body).Ready) != 0 {
				t.Fatal("queued recheck marked ready")
			}
			h.verifyMigration(t, dst, code, nil)
			check := h.rule(t, dst).Verify
			if check.Code != code || check.State != "ok" || check.NextAt <= check.CheckedAt || code == executor.VerifyTunnelFailed && check.Retries != 1 {
				t.Fatalf("retry policy changed: %+v", check)
			}
			if len(h.migrateRules(t, "route", body).Ready) != 0 || h.rule(t, key).SourceGraceUntil != grace {
				t.Fatal("negative probe was ready or reset grace")
			}
			if err := h.app.Store.View(func(s *State) error {
				for _, k := range []string{key, dst} {
					r, _ := LoadDoc[UserRule](s, "user_rules", k)
					for _, admin := range []bool{false, true} {
						v := relayRuleView(s, r, admin, time.Now().UnixMilli()).CrossMigration
						if v == nil || v.DownloadReadyAt != 0 || v.SourceGraceUntil != 0 {
							t.Errorf("stale readiness in view %+v", v)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil); w.Code != 409 {
				t.Fatalf("member finalize: %d", w.Code)
			}
			if w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/user-rules/"+h.rule(t, key).ID+"/finalize-migration", nil); w.Code != 409 {
				t.Fatalf("admin finalize: %d", w.Code)
			}
			h.editRule(t, key, func(r *UserRule) { r.SourceGraceUntil = time.Now().UnixMilli() - 1 })
			cleanup := func() {
				if err := h.app.Store.Update(func(s *State) error { return relayCleanup(s, time.Now().UnixMilli()) }); err != nil {
					t.Fatal(err)
				}
			}
			cleanup()
			if src := h.rule(t, key); src.State == "revoking" || src.SealedConfig == "" {
				t.Fatal("expired grace revoked usable source")
			}
			h.verifyAction(t, dst, "recheck")
			h.verifyMigration(t, dst, executor.VerifyOK, nil)
			cleanup()
			if h.rule(t, key).State != "revoking" {
				t.Fatal("fresh success did not permit cutover")
			}
		})
	}
}

func TestRelayCrossRouteVerifyPolicy(t *testing.T) {
	for _, mode := range []string{"exempt", "off", "log", "config"} {
		t.Run(mode, func(t *testing.T) {
			h, key := migrationFixture(t, 4)
			setDonation(t, h.relayV2Fixture, "enforce")
			body := h.crossBatch(t)
			dst := h.user.ID + ":b"
			switch mode {
			case "config":
				h.verifyMigration(t, dst, executor.VerifyOK, nil)
				h.settle(t)
				if len(h.migrateRules(t, "route", body).Ready) != 1 {
					t.Fatal("missing initial readiness")
				}
				h.editRule(t, dst, func(r *UserRule) { r.TargetHash += "changed" })
				if len(h.migrateRules(t, "route", body).Ready) != 0 {
					t.Fatal("proof reused on changed configuration")
				}
				if err := h.app.Store.View(func(s *State) error {
					r, _ := LoadDoc[UserRule](s, "user_rules", dst)
					now := time.Now().UnixMilli()
					if changed, _ := relayVerifyMaintain(s, &r, relayVerifySettings(s), now); !changed || r.Verify.NextAt != now {
						t.Error("no fresh check scheduled")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				h.verifyAction(t, dst, "recheck")
				h.verifyMigration(t, dst, executor.VerifyOK, nil)
			case "exempt":
				h.verifyAction(t, dst, "exempt")
			default:
				setDonation(t, h.relayV2Fixture, mode)
			}
			h.settle(t)
			if len(h.migrateRules(t, "route", body).Ready) != 1 {
				t.Fatal("eligible target blocked")
			}
			w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil)
			if w.Code != 200 || h.rule(t, key).State != "revoking" {
				t.Fatalf("finalize: %d", w.Code)
			}
		})
	}
}

func TestRelayVerifyDiscardsSupersededResults(t *testing.T) {
	for _, action := range []string{"exempt", "version", "config", "recheck"} {
		t.Run(action, func(t *testing.T) {
			h, _ := migrationFixture(t, 4)
			setDonation(t, h.relayV2Fixture, "enforce")
			h.crossBatch(t)
			dst := h.user.ID + ":b"
			h.verifyAction(t, dst, "recheck")
			var want RuleVerify
			h.verifyMigration(t, dst, executor.VerifyOK, func() {
				switch action {
				case "version":
					h.editRule(t, dst, func(r *UserRule) { r.Version++ })
				case "config":
					h.editRule(t, dst, func(r *UserRule) { r.SealedConfig += "changed" })
				default:
					h.verifyAction(t, dst, action)
				}
				want = *h.rule(t, dst).Verify
			})
			if got := h.rule(t, dst).Verify; *got != want || action == "exempt" && got.State != "exempt" || action == "recheck" && !got.Manual {
				t.Fatalf("stale result overwrote %s: %+v", action, got)
			}
			if action == "recheck" {
				h.verifyMigration(t, dst, executor.VerifyOK, nil)
				if got := h.rule(t, dst).Verify; got.State != "ok" || got.Manual {
					t.Fatal("new request did not complete")
				}
			}
		})
	}
}

func TestRelayCrossRouteLegacyArchivedReplay(t *testing.T) {
	h, key := migrationFixture(t, 4)
	body := h.crossBatch(t)
	if err := h.app.Store.Update(func(s *State) error { DeleteDoc(s, relayBatchCollection, body["migrationId"].(string)); return nil }); err != nil {
		t.Fatal(err)
	}
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	h.settle(t)
	if w := commerceTestRequest(h.mux, h.user, http.MethodDelete, "/api/user/routes/b/rules", nil); w.Code != 202 {
		t.Fatal(w.Code)
	}
	h.settle(t)
	h.create(t, "route")
	h.settle(t)
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/routes/route/migrate-rules", body)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "新批次号") || h.rule(t, key).MigratedToRuleID != "" {
		t.Fatalf("archived replay: %d %s", w.Code, w.Body)
	}
	body["migrationId"] = "replacement-batch"
	if len(h.migrateRules(t, "route", body).Accepted) != 1 {
		t.Fatal("legitimate new batch blocked")
	}
}
