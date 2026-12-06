package control

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// agentPayload is the stored node as the editor sends it, after edit.
func (f *relayV2Fixture) agentPayload(id string, edit func(map[string]any)) map[string]any {
	var agent RelayAgent
	_ = f.app.Store.View(func(s *State) error { agent, _ = LoadDoc[RelayAgent](s, "relay_agents", id); return nil })
	raw, _ := json.Marshal(agent)
	payload := map[string]any{}
	_ = json.Unmarshal(raw, &payload)
	if edit != nil {
		edit(payload)
	}
	return payload
}

func (f *relayV2Fixture) previewAgent(t *testing.T, id string, edit func(map[string]any)) relayImpact {
	t.Helper()
	w := commerceTestRequest(f.mux, frontSourceAdmin, http.MethodPost, "/api/admin/relay-agents/"+id+"/preview-save", f.agentPayload(id, edit))
	if w.Code != http.StatusOK {
		t.Fatalf("preview node: %d %s", w.Code, w.Body.String())
	}
	var impact relayImpact
	if err := json.Unmarshal(w.Body.Bytes(), &impact); err != nil {
		t.Fatal(err)
	}
	return impact
}

func (f *relayV2Fixture) saveAgent(id string, edit func(map[string]any)) *httptestResponse {
	w := commerceTestRequest(f.mux, frontSourceAdmin, http.MethodPut, "/api/admin/relay-agents/"+id, f.agentPayload(id, edit))
	return &httptestResponse{w.Code, w.Body.String()}
}

type httptestResponse struct {
	Code int
	Body string
}

// confirmAgent previews a node edit, then saves it with the preview's fingerprint.
func (f *relayV2Fixture) confirmAgent(t *testing.T, id string, edit func(map[string]any)) relayImpact {
	t.Helper()
	impact := f.previewAgent(t, id, edit)
	if len(impact.Blockers) > 0 {
		t.Fatalf("node preview blocked: %v", impact.Blockers)
	}
	if w := f.saveAgent(id, func(p map[string]any) {
		edit(p)
		p["confirmImpact"], p["previewFingerprint"] = true, impact.PreviewFingerprint
	}); w.Code != http.StatusOK {
		t.Fatalf("confirmed node save: %d %s", w.Code, w.Body)
	}
	return impact
}

// autoEntryTunnel runs entry 0 → exit 1 on a route following the entry
// node's addresses.
func autoEntryTunnel(t *testing.T) (*hopFixture, string) {
	t.Helper()
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, nil, []int{1})
	if err := h.app.Store.Update(func(s *State) error {
		route, _ := LoadDoc[Route](s, "routes", "route")
		route.EntryAddress, route.EntryAddresses, route.EntryAuto = "", nil, true
		return SaveDoc(s, "routes", "route", route)
	}); err != nil {
		t.Fatal(err)
	}
	h.create(t, "route")
	h.settle(t)
	return h, h.user.ID + ":route"
}

const replacementIP = "1.0.0.1"

func TestRelayNodeAddressReplacedInTwoStepsWithoutRedeploying(t *testing.T) {
	h, key := autoEntryTunnel(t)
	before := h.rule(t, key)
	oldIP := h.agents[0].Address

	// One step would switch the exit's ACL before the entry's outbound
	// address moves.
	replace := func(p map[string]any) { p["address"], p["addresses"] = replacementIP, []string{replacementIP} }
	if impact := h.previewAgent(t, h.agents[0].ID, replace); impact.ImpactLevel != "blocked" || !strings.Contains(strings.Join(impact.Blockers, ""), "分两步") {
		t.Fatalf("single-step replace of an upstream: %+v", impact)
	}

	// Step 1: add the new address. The exit admits both.
	add := func(p map[string]any) { p["addresses"] = []string{oldIP, replacementIP} }
	if w := h.saveAgent(h.agents[0].ID, add); w.Code == http.StatusOK || !strings.Contains(w.Body, "预览") {
		t.Fatalf("an address change disturbing rules saved unconfirmed: %d %s", w.Code, w.Body)
	}
	impact := h.confirmAgent(t, h.agents[0].ID, add)
	if impact.InPlaceRuleCount != 1 || impact.MigratingRuleCount != 0 || impact.RedownloadRuleCount != 0 {
		t.Fatalf("adding an address: %+v", impact)
	}
	h.settle(t)
	widened := h.rule(t, key)
	if got := widened.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{oldIP, replacementIP}) {
		t.Fatalf("exit ACL after adding the address: %v", got)
	}
	if widened.State != "active" || widened.EntryAddress != oldIP {
		t.Fatalf("rule after step 1: %s %s", widened.State, widened.EntryAddress)
	}

	// Step 2: drop the old address. The entry address moves with it.
	impact = h.confirmAgent(t, h.agents[0].ID, replace)
	if impact.RedownloadRuleCount != 1 || impact.ImpactLevel != "redownload" {
		t.Fatalf("removing the old address: %+v", impact)
	}
	h.settle(t)
	after := h.rule(t, key)
	if got := after.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{replacementIP}) {
		t.Fatalf("exit ACL after removing the old address: %v", got)
	}
	if after.EntryAddress != replacementIP || after.EntryPort != before.EntryPort || after.EntryAddressUpdatedAt == 0 || after.State != "active" {
		t.Fatalf("rule after step 2: %s:%d %s", after.EntryAddress, after.EntryPort, after.State)
	}
	if !strings.Contains(h.sealedConfig(t, after), replacementIP) {
		t.Fatal("the configuration still names the old address")
	}
	for i, seg := range after.Segments {
		if seg.DeployID != "" || seg.Runtime.ListenPort != before.Segments[i].Runtime.ListenPort {
			t.Fatal("an address change redeployed a segment")
		}
	}
	if route := h.storedRoute(t, "route"); route.EntryAddress != replacementIP {
		t.Fatalf("route entry address %s", route.EntryAddress)
	}
	if n := h.audits(t, "relay_agent.addresses"); n != 2 {
		t.Fatalf("address changes audited %d times", n)
	}
}

func TestRelayNodeSingleStepReplaceWhenForced(t *testing.T) {
	h, key := autoEntryTunnel(t)
	force := func(p map[string]any) {
		p["address"], p["addresses"] = replacementIP, []string{replacementIP}
		p["forceSingleStepReplace"] = true
	}
	// The editor previews without confirming, and must see the swap.
	preview := h.previewAgent(t, h.agents[0].ID, force)
	if len(preview.Blockers) > 0 || !preview.RequiresConfirm {
		t.Fatalf("forced replace preview: %+v", preview)
	}
	if w := h.saveAgent(h.agents[0].ID, func(p map[string]any) {
		force(p)
		p["previewFingerprint"] = preview.PreviewFingerprint
	}); w.Code != http.StatusConflict {
		t.Fatalf("forced replace saved unconfirmed: %d %s", w.Code, w.Body)
	}
	impact := h.confirmAgent(t, h.agents[0].ID, force)
	if !strings.Contains(strings.Join(impact.Warnings, ""), "强制单步替换") {
		t.Fatalf("forced replace without its warning: %+v", impact)
	}
	h.settle(t)
	if got := h.rule(t, key).Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{replacementIP}) {
		t.Fatalf("exit ACL %v", got)
	}
}

func TestRelayNodeAddressRefusedWhenStillReferencedOrShared(t *testing.T) {
	h, key := autoEntryTunnel(t)
	extra := "1.0.0.2"
	// A pinned connection address cannot disappear.
	h.confirmAgent(t, h.agents[1].ID, func(p map[string]any) { p["addresses"] = []string{h.agents[1].Address, extra} })
	h.settle(t)
	if w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) {
		exit := h.stage(1)
		exit.ConnectIP = extra
		p["exit"] = exit
		impact := h.previewRoute(t, "route", func(q map[string]any) { q["exit"] = exit })
		p["confirmImpact"], p["previewFingerprint"] = true, impact.PreviewFingerprint
	}); w.Code != http.StatusOK {
		t.Fatalf("pin connect IP: %d %s", w.Code, w.Body.String())
	}
	h.settle(t)
	if impact := h.previewAgent(t, h.agents[1].ID, func(p map[string]any) { p["addresses"] = []string{h.agents[1].Address} }); !strings.Contains(strings.Join(impact.Blockers, ""), "连接 IP") {
		t.Fatalf("removing a pinned connect IP: %+v", impact)
	}

	// A new shared address cannot put one port on two nodes.
	rule := h.rule(t, key)
	if err := h.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[2].ID)
		agent.PortRanges = []PortRange{{Start: rule.Segments[1].Runtime.ListenPort, End: rule.Segments[1].Runtime.ListenPort}}
		if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
			return err
		}
		other := rule
		// A rule still being revoked holds its port as well.
		other.ID, other.RouteID, other.State = commerceID(), "elsewhere", "revoking"
		other.Segments = []RelaySegment{rule.Segments[1]}
		other.Segments[0].AgentID = h.agents[2].ID
		other.Segments[0].Runtime.ID = other.ID
		return SaveDoc(s, "user_rules", h.user.ID+":elsewhere", other)
	}); err != nil {
		t.Fatal(err)
	}
	impact := h.previewAgent(t, h.agents[2].ID, func(p map[string]any) { p["addresses"] = []string{h.agents[2].Address, extra} })
	if !strings.Contains(strings.Join(impact.Blockers, ""), "共用") {
		t.Fatalf("a shared address with a clashing port: %+v", impact)
	}
}

func TestRelayUnreferencedNodeAddressChangeNeedsNoConfirmation(t *testing.T) {
	h, _ := autoEntryTunnel(t)
	impact := h.previewAgent(t, h.agents[2].ID, func(p map[string]any) { p["address"], p["addresses"] = replacementIP, []string{replacementIP} })
	if impact.RequiresConfirm || len(impact.Blockers) > 0 {
		t.Fatalf("unreferenced node: %+v", impact)
	}
	if w := h.saveAgent(h.agents[2].ID, func(p map[string]any) { p["address"], p["addresses"] = replacementIP, []string{replacementIP} }); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
}
