package control

import (
	"fmt"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// Each customer has two independent two-node tunnels in the grace period.
// Issue real commands so every ACK hits the durable history and live rule.
func benchmarkMigrationPairs(b *testing.B) (*hopFixture, []relayruntime.V2Ack) {
	h := newHopFixture(b, 4)
	h.tunnel(b, "a", 0, nil, []int{1})
	h.tunnel(b, "b", 2, nil, []int{3})
	var acks []relayruntime.V2Ack
	if err := h.app.Store.Update(func(s *State) error {
		now := time.Now().UnixMilli()
		ctrl := RelayV2Control{Epoch: commerceID()}
		if err := SaveDoc(s, "relay_v2_control", "default", ctrl); err != nil {
			return err
		}
		var catalogs [4]RelayV2Catalog
		for i, a := range h.agents {
			a.ProtocolVersion = 2
			a.PortRanges = []PortRange{{Start: 21000, End: 21999}}
			if err := SaveDoc(s, "relay_agents", a.ID, a); err != nil {
				return err
			}
			catalogs[i] = RelayV2Catalog{AgentID: a.ID, ControlEpoch: ctrl.Epoch, InstanceID: h.requests[i].AgentInstanceID}
		}
		for j := 0; j < 200; j++ {
			u := *s.Users[h.user.ID]
			u.ID = commerceID()
			u.Email = u.ID + "@example.com"
			s.Users[u.ID] = &u
			ids := []string{commerceID(), commerceID()}
			for k, route := range []string{"a", "b"} {
				rule := UserRule{ID: ids[k], UserID: u.ID, RouteID: route, State: "active", Version: 1, TrafficMode: "both", TrafficMultiplierPermille: 1000, TargetHost: "1.1.1.1", TargetPort: 443, EntryAddress: h.agents[k*2].Address, EntryPort: 21000 + j, DownloadReadyAt: now, CrossMigrationID: "bench-migration", SourceGraceHours: 48}
				if k == 0 {
					rule.MigratedToRuleID = ids[1]
					rule.SourceGraceUntil = now + 48*3600000
				} else {
					rule.MigratedFromRuleID = ids[0]
				}
				var err error
				rule.SealedConfig, err = h.app.Seal([]byte(relayTestConfig))
				if err != nil {
					return err
				}
				for i := k * 2; i < k*2+2; i++ {
					a := h.agents[i]
					dst := "1.1.1.1:443"
					if i%2 == 0 {
						dst = fmt.Sprintf("%s:%d", h.agents[i+1].Address, 21000+j)
					}
					seg := RelaySegment{AgentID: a.ID, Runtime: relayruntime.Rule{ID: rule.ID, Version: 1, ListenPort: 21000 + j, Protocol: "tcp", RateMbps: 5, Targets: []string{dst}, Strategy: "round", Billing: i%2 == 1}}
					if err := h.app.relayV2IssueSegment(s, &catalogs[i], a, &rule, &seg, "upsert", "authorized"); err != nil {
						return err
					}
					seg.AckState, seg.AppliedGeneration, seg.EverReady = "ready", seg.ConfigGeneration, true
					rule.Segments = append(rule.Segments, seg)
					key := a.ID + ":" + rule.ID
					cmd, _ := LoadDoc[RelayV2Command](s, "relay_v2_commands", key)
					cmd.AckState = "ready"
					if err := SaveDoc(s, "relay_v2_commands", key, cmd); err != nil {
						return err
					}
					if i == 0 {
						acks = append(acks, relayruntime.V2Ack{RuleID: rule.ID, CommandID: cmd.CommandID, Generation: cmd.Generation, RuntimeHash: cmd.RuntimeHash, State: "ready"})
					}
				}
				if err := SaveDoc(s, "user_rules", u.ID+":"+route, rule); err != nil {
					return err
				}
			}
		}
		for i, cat := range catalogs {
			if err := SaveDoc(s, "relay_v2_catalogs", cat.AgentID, cat); err != nil {
				return err
			}
			h.requests[i].ControlEpoch, h.requests[i].AppliedRevision = ctrl.Epoch, cat.Revision
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	return h, acks
}
func BenchmarkRelayAdvanceCrossMigrations200(b *testing.B) {
	h, _ := benchmarkMigrationPairs(b)
	var st *State
	if err := h.app.Store.View(func(s *State) error { st = s; return nil }); err != nil {
		b.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for b.Loop() {
		if err := relayAdvanceCrossMigrations(st, now); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkRelaySyncAgentV2200(b *testing.B) {
	h, acks := benchmarkMigrationPairs(b)
	if len(acks) != 200 {
		b.Fatal("missing ACKs")
	}
	for b.Loop() {
		out := h.sync(b, 0, acks...)
		if out.Status != "ready" || len(out.Commands) != 0 {
			b.Fatalf("unexpected sync: %s, %d commands", out.Status, len(out.Commands))
		}
	}
}
