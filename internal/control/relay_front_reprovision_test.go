package control

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

const reprovisionHost = "149.112.112.112"

// frontOpFixture is a running two-node tunnel, its rule without a front.
func frontOpFixture(t *testing.T) (*hopFixture, string) {
	t.Helper()
	h := newHopFixture(t, 2)
	h.tunnel(t, "route", 0, nil, []int{1})
	h.create(t, "route")
	h.settle(t)
	t.Cleanup(func() { h.app.relayWorkCancel(); h.app.relayWorkWG.Wait() })
	return h, h.user.ID + ":route"
}

func (h *hopFixture) frontOp(t *testing.T, kind, host string) *httptest.ResponseRecorder {
	t.Helper()
	front := taskSSHFixture()
	front.Host = host
	return commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/"+kind+"-front", map[string]any{"front": front})
}

// stubFront deploys fronts at port 31000; fail makes it fail instead.
func (h *hopFixture) stubFront(fail error, during func()) {
	h.app.SetFrontProvisioner(func(_ context.Context, _ string, ssh executor.SSH, target string, port int, udp bool) (executor.Hop, error) {
		if during != nil {
			during()
		}
		if fail != nil {
			return executor.Hop{}, fail
		}
		return executor.Hop{FromHost: ssh.Host, FromPort: 31000, ToHost: target, ToPort: port, UDP: udp}, nil
	})
}

// awaitFrontOp settles the nodes until the worker has finished.
func (h *hopFixture) awaitFrontOp(t *testing.T, key string) UserRule {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		h.settle(t)
		if rule := h.rule(t, key); rule.FrontOp == nil {
			h.settle(t)
			return h.rule(t, key)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the front operation did not finish")
	return UserRule{}
}

func (h *hopFixture) sealedConfig(t *testing.T, rule UserRule) string {
	t.Helper()
	raw, err := h.app.Open(rule.SealedConfig)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRelayAttachFrontRestoresARuleARequireFrontRoutePaused(t *testing.T) {
	h, key := frontOpFixture(t)
	before := h.rule(t, key)
	impact := h.confirmRoute(t, "route", func(p map[string]any) { p["requireFront"] = true })
	if impact.ImpactLevel != "pause" || impact.PausedByPolicyCount != 1 || !strings.Contains(strings.Join(impact.Warnings, ""), "绑定自备前置机") {
		t.Fatalf("require front impact %+v", impact)
	}
	h.settle(t)
	if c := h.command(t, h.agents[0].ID+":"+before.ID); c.Action != "pause" {
		t.Fatalf("the rule without a front kept running: %s", c.Action)
	}

	h.stubFront(nil, nil)
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != http.StatusAccepted || strings.Contains(w.Body.String(), "prevAllowedSources") {
		t.Fatalf("attach: %d %s", w.Code, w.Body.String())
	}
	started := h.rule(t, key)
	if started.FrontOp == nil || started.FrontOp.Kind != "attach" || !slices.Equal(started.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) {
		t.Fatalf("attach did not open the entry to the front: %+v", started.FrontOp)
	}
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != http.StatusConflict {
		t.Fatal("a second front operation was accepted")
	}
	after := h.awaitFrontOp(t, key)
	if !after.HasFront || after.FrontHost != frontSourceHost || after.EntryAddress != frontSourceHost || after.EntryPort != 31000 || after.FrontOpNotice != "attach_done" || after.EntryAddressUpdatedAt == 0 {
		t.Fatalf("attached rule %+v", after)
	}
	if after.FrontTargetHost != h.agents[0].Address || after.FrontTargetPort != before.Segments[0].Runtime.ListenPort {
		t.Fatalf("front target %s:%d", after.FrontTargetHost, after.FrontTargetPort)
	}
	if config := h.sealedConfig(t, after); !strings.Contains(config, frontSourceHost) || !strings.Contains(config, "31000") {
		t.Fatalf("configuration not pointed at the front: %s", config)
	}
	if after.State != "active" || h.command(t, h.agents[0].ID+":"+before.ID).Action != "upsert" {
		t.Fatalf("attached rule not running: %s", after.State)
	}
	if n := h.audits(t, "relay_rule.attach_front"); n != 1 {
		t.Fatalf("attach audited %d times", n)
	}
}

func TestRelayAttachFrontFailureKeepsTheRule(t *testing.T) {
	h, key := frontOpFixture(t)
	before := h.rule(t, key)
	h.stubFront(errors.New("simulated deploy failure"), nil)
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != http.StatusAccepted {
		t.Fatalf("attach: %d %s", w.Code, w.Body.String())
	}
	after := h.awaitFrontOp(t, key)
	if after.State != "active" || after.HasFront || after.FrontOpNotice != "attach_check_customer_vps" || after.EntryPort != before.EntryPort {
		t.Fatalf("failed attach changed the rule: %s %v %s", after.State, after.HasFront, after.FrontOpNotice)
	}
	if len(after.Segments[0].Runtime.AllowedSources) != 0 {
		t.Fatalf("the entry ACL was not restored: %v", after.Segments[0].Runtime.AllowedSources)
	}
	if h.sealedConfig(t, after) != h.sealedConfig(t, before) {
		t.Fatal("a failed attach rewrote the configuration")
	}
}

func TestRelayReprovisionFrontKeepsTheOldFrontUntilTheNewOneRuns(t *testing.T) {
	h, key := frontOpFixture(t)
	h.stubFront(nil, nil)
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != http.StatusAccepted {
		t.Fatalf("attach: %d %s", w.Code, w.Body.String())
	}
	attached := h.awaitFrontOp(t, key)

	var during []string
	h.stubFront(nil, func() {
		rule := h.rule(t, key)
		during = slices.Clone(rule.Segments[0].Runtime.AllowedSources)
		// As ProvisionFront records its task on the operation.
		h.editRule(t, key, func(r *UserRule) { r.FrontOp.TaskID = "new-front-task" })
	})
	if w := h.frontOp(t, "reprovision", reprovisionHost); w.Code != http.StatusAccepted {
		t.Fatalf("reprovision: %d %s", w.Code, w.Body.String())
	}
	if got := h.rule(t, key).Segments[0].Runtime.AllowedSources; !slices.Equal(got, []string{frontSourceHost, reprovisionHost}) {
		t.Fatalf("the entry does not admit both fronts while deploying: %v", got)
	}
	after := h.awaitFrontOp(t, key)
	if !slices.Equal(during, []string{frontSourceHost, reprovisionHost}) {
		t.Fatalf("the new front was deployed before the entry admitted it: %v", during)
	}
	if after.FrontHost != reprovisionHost || after.EntryAddress != reprovisionHost || after.FrontTaskID != "new-front-task" || after.FrontOpNotice != "reprovision_done" || after.EntryAddressUpdatedAt < attached.EntryAddressUpdatedAt {
		t.Fatalf("reprovisioned rule %+v", after)
	}
	if got := after.Segments[0].Runtime.AllowedSources; !slices.Equal(got, []string{reprovisionHost}) {
		t.Fatalf("the entry still admits the old front: %v", got)
	}
	if after.State != "active" || !strings.Contains(h.sealedConfig(t, after), reprovisionHost) {
		t.Fatal("reprovisioned rule not running the new front")
	}
}

func TestRelayFrontOperationsRefusedWhereTheyCannotRun(t *testing.T) {
	h, key := frontOpFixture(t)
	h.stubFront(nil, nil)
	if w := h.frontOp(t, "reprovision", frontSourceHost); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "绑定自备前置机") {
		t.Fatalf("reprovision without a front: %d %s", w.Code, w.Body.String())
	}
	if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true}); w.Code != http.StatusOK {
		t.Fatalf("pause: %d %s", w.Code, w.Body.String())
	}
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "恢复") {
		t.Fatalf("attach on a paused rule: %d %s", w.Code, w.Body.String())
	}
	if w := h.frontOp(t, "attach", h.agents[1].Address); w.Code != http.StatusConflict {
		t.Fatal("a route node was accepted as a customer front")
	}
	if got := h.rule(t, key); got.FrontOp != nil {
		t.Fatal("a refused request started an operation")
	}
}

func TestRelayFrontOperationBlocksRouteChangesUntilItEnds(t *testing.T) {
	h, key := frontOpFixture(t)
	h.editRule(t, key, func(r *UserRule) {
		r.FrontOp = &RuleFrontOp{ID: commerceID(), Kind: "attach", FrontHost: frontSourceHost, StartedAt: time.Now().UnixMilli()}
	})
	impact := h.previewRoute(t, "route", func(p map[string]any) {
		exit := h.stage(1)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	if impact.ImpactLevel != "blocked" || !strings.Contains(strings.Join(impact.Blockers, ""), "前置机正在部署") {
		t.Fatalf("a route change during a front operation: %+v", impact)
	}
}

func TestRelayCleanupAbandonsAFrontOperationWithoutItsWorker(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dispatched bool
		notice     string
	}{{"undispatched", false, "attach_front_failed"}, {"dispatched", true, "attach_check_customer_vps"}} {
		t.Run(tc.name, func(t *testing.T) {
			h, key := frontOpFixture(t)
			now := time.Now().UnixMilli()
			h.editRule(t, key, func(r *UserRule) {
				op := &RuleFrontOp{ID: commerceID(), Kind: "attach", FrontHost: frontSourceHost, StartedAt: now, PrevAllowedSources: []string{}}
				if tc.dispatched {
					op.DispatchedAt = now
				}
				r.FrontOp = op
				r.Segments[0].Runtime.AllowedSources = []string{frontSourceHost}
			})
			if err := h.app.Store.Update(func(s *State) error { return relayCleanup(s, now+60*1000) }); err != nil {
				t.Fatal(err)
			}
			if h.rule(t, key).FrontOp == nil {
				t.Fatal("a live operation was abandoned early")
			}
			if err := h.app.Store.Update(func(s *State) error { return relayCleanup(s, now+relayFrontOpTaskMS+relayFrontOpDispatchMS) }); err != nil {
				t.Fatal(err)
			}
			rule := h.rule(t, key)
			if rule.FrontOp != nil || rule.FrontOpNotice != tc.notice || rule.State == "revoking" || len(rule.Segments[0].Runtime.AllowedSources) != 0 || !rule.Segments[0].FrontSourcesPending {
				t.Fatalf("abandoned operation: %+v notice %s", rule.FrontOp, rule.FrontOpNotice)
			}
		})
	}
}

func TestRelayEntryAddressChangeRewritesConfigurationsInPlace(t *testing.T) {
	h, key := frontOpFixture(t)
	before := h.rule(t, key)
	impact := h.confirmRoute(t, "route", func(p map[string]any) { p["entryAddress"] = "relay.example.com" })
	if impact.ImpactLevel != "redownload" || impact.RedownloadRuleCount != 1 || !impact.RequiresConfirm {
		t.Fatalf("entry address impact %+v", impact)
	}
	after := h.rule(t, key)
	if after.EntryAddress != "relay.example.com" || after.EntryPort != before.EntryPort || after.EntryAddressUpdatedAt == 0 || after.Version != before.Version {
		t.Fatalf("entry address change: %s:%d v%d", after.EntryAddress, after.EntryPort, after.Version)
	}
	if config := h.sealedConfig(t, after); !strings.Contains(config, "relay.example.com") || !strings.Contains(config, strconv.Itoa(before.EntryPort)) {
		t.Fatalf("configuration not rewritten: %s", config)
	}
	if issued := h.settle(t); len(issued[0]) != 0 || len(issued[1]) != 0 {
		t.Fatal("an entry address change reconfigured a node")
	}
}

func TestRelayEntryAddressChangeAsksFrontedRulesToUpdateTheirFront(t *testing.T) {
	h, key := frontOpFixture(t)
	h.stubFront(nil, nil)
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != http.StatusAccepted {
		t.Fatalf("attach: %d %s", w.Code, w.Body.String())
	}
	attached := h.awaitFrontOp(t, key)
	if err := h.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[0].ID)
		agent.Addresses = append(agent.Addresses, "8.8.8.9")
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	}); err != nil {
		t.Fatal(err)
	}
	impact := h.confirmRoute(t, "route", func(p map[string]any) { p["entryAddress"] = "8.8.8.9" })
	if impact.FrontRedeployRuleCount != 1 || !impact.RequiresConfirm {
		t.Fatalf("fronted entry address impact %+v", impact)
	}
	after := h.rule(t, key)
	if !after.FrontReprovisionNeeded || after.EntryAddress != attached.EntryAddress || h.sealedConfig(t, after) != h.sealedConfig(t, attached) {
		t.Fatal("a fronted rule's configuration was rewritten instead of asking for a front update")
	}
}
