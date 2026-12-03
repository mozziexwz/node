package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"
)

func setupOrderingTest(t *testing.T) (*App, *TaskService, *http.ServeMux, *User, *User) {
	t.Helper()
	app, err := New(Config{
		Version:       "v2.20.0",
		DataDir:       t.TempDir(),
		PublicURL:     "https://panel.example.test",
		AdminEmail:    "10000001@qq.com",
		AdminPassword: "TestPassword!#99",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	mux := http.NewServeMux()
	app.RegisterIdentity(mux)
	app.RegisterCommerce(mux)
	app.RegisterRelay(mux)
	tasks := NewTaskService(app)
	tasks.Register(mux)
	app.RegisterAgentUpgrades(mux, tasks)
	NewBackupService(app).Register(mux)

	var admin *User
	member := &User{
		ID:           "member-order-1",
		Email:        "member-order@example.test",
		Role:         "member",
		Status:       "active",
		Level:        3,
		ExpiresAt:    time.Now().Add(24 * time.Hour).UnixMilli(),
		TrafficTotal: 100 * 1e9,
		CreatedAt:    time.Now().UnixMilli(),
	}
	if err := app.Store.Update(func(s *State) error {
		for _, u := range s.Users {
			if u.Role == "admin" {
				admin = u
			}
		}
		s.Users[member.ID] = member
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return app, tasks, mux, admin, member
}

func TestListDocsDeterministic(t *testing.T) {
	type doc struct {
		ID string `json:"id"`
	}
	s := &State{Docs: map[string]map[string]json.RawMessage{}}
	for i := 20; i >= 1; i-- {
		id := fmt.Sprintf("item-%02d", i)
		if err := SaveDoc(s, "sample", id, doc{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	first := ListDocs[doc](s, "sample")
	if len(first) != 20 {
		t.Fatalf("got %d items, want 20", len(first))
	}
	for round := 0; round < 30; round++ {
		got := ListDocs[doc](s, "sample")
		if !slices.Equal(got, first) {
			t.Fatalf("round %d order drifted: got %v, want %v", round, got, first)
		}
	}
}

func TestDeterministicListEndpoints(t *testing.T) {
	app, _, mux, admin, _ := setupOrderingTest(t)
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		for _, a := range []RelayAgent{
			{ID: "ag-3", Name: "沪日ix", Address: "198.51.100.3", Capability: "relay", Enabled: true},
			{ID: "ag-1", Name: "dmithus780", Address: "198.51.100.1", Capability: "relay", Enabled: true},
			{ID: "ag-2", Name: "jpggv", Address: "198.51.100.2", Capability: "relay", Enabled: true},
			{ID: "ag-4", Name: "广港ix", Address: "198.51.100.4", Capability: "relay", Enabled: true},
		} {
			if err := SaveDoc(s, "relay_agents", a.ID, a); err != nil {
				return err
			}
		}
		for _, e := range []ExecutorRecord{
			{ID: "ex-3", Name: "exec-c", Status: "active", CreatedAt: now + 300},
			{ID: "ex-1", Name: "exec-a", Status: "active", CreatedAt: now + 100},
			{ID: "ex-2", Name: "exec-b", Status: "active", CreatedAt: now + 200},
		} {
			if err := SaveDoc(s, "executors", e.ID, e); err != nil {
				return err
			}
		}
		for _, ch := range []PaymentChannel{
			{ID: "ch-2", Name: "微信渠道", Version: "v1", Type: "wxpay", Enabled: true},
			{ID: "ch-1", Name: "支付宝渠道", Version: "v1", Type: "alipay", Enabled: true},
		} {
			if err := SaveDoc(s, "payment_channels", ch.ID, ch); err != nil {
				return err
			}
		}
		for _, bt := range []BackupTarget{
			{ID: "bt-2", Name: "远程 B", Host: "198.51.100.20", Port: 22, User: "root", Path: "/backup"},
			{ID: "bt-1", Name: "远程 A", Host: "198.51.100.21", Port: 22, User: "root", Path: "/backup"},
		} {
			if err := SaveDoc(s, "backup_targets", bt.ID, bt); err != nil {
				return err
			}
		}
		for _, c := range []struct {
			id        string
			code      string
			createdAt int64
		}{
			{"card-1", "MSB-AAA1", now + 100},
			{"card-2", "MSB-AAA2", now + 300},
			{"card-3", "MSB-AAA3", now + 300},
		} {
			sealed, err := app.Seal([]byte(c.code))
			if err != nil {
				return err
			}
			if err := SaveDoc(s, "cards", c.id, BalanceCard{
				ID:          c.id,
				CodeHash:    commerceHash(c.code),
				SealedCode:  sealed,
				AmountCents: 100,
				CardVersion: 2,
				MaxUses:     1,
				Status:      "active",
				CreatedAt:   c.createdAt,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	extractIDs := func(path, key string) []string {
		rec := authedJSON(t, mux, app, admin, "GET", path, "")
		if rec.Code != 200 {
			t.Fatalf("GET %s -> %d: %s", path, rec.Code, rec.Body.String())
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		var rows []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(payload[key], &rows); err != nil {
			t.Fatalf("decode %s[%s]: %v", path, key, err)
		}
		ids := make([]string, 0, len(rows))
		for _, item := range rows {
			ids = append(ids, item.ID)
		}
		return ids
	}

	wantAgents := []string{"ag-1", "ag-2", "ag-4", "ag-3"} // dmithus780 < jpggv < 广港ix < 沪日ix
	wantExecs := []string{"ex-1", "ex-2", "ex-3"}
	wantChannels := []string{"ch-2", "ch-1"} // 微信渠道 (U+5FAE) < 支付宝渠道 (U+652F)
	wantTargets := []string{"bt-1", "bt-2"}
	wantCards := []string{"card-2", "card-3", "card-1"} // CreatedAt desc, ID asc

	for round := 0; round < 12; round++ {
		if got := extractIDs("/api/admin/relay-agents", "agents"); !slices.Equal(got, wantAgents) {
			t.Fatalf("round %d agents = %v, want %v", round, got, wantAgents)
		}
		if got := extractIDs("/api/admin/executors", "executors"); !slices.Equal(got, wantExecs) {
			t.Fatalf("round %d executors = %v, want %v", round, got, wantExecs)
		}
		if got := extractIDs("/api/admin/payment-channels", "channels"); !slices.Equal(got, wantChannels) {
			t.Fatalf("round %d channels = %v, want %v", round, got, wantChannels)
		}
		if got := extractIDs("/api/admin/backup-targets", "targets"); !slices.Equal(got, wantTargets) {
			t.Fatalf("round %d targets = %v, want %v", round, got, wantTargets)
		}
		if got := extractIDs("/api/admin/cards", "cards"); !slices.Equal(got, wantCards) {
			t.Fatalf("round %d cards = %v, want %v", round, got, wantCards)
		}
	}
}

func TestRelayAgentReorderPersistenceAndValidation(t *testing.T) {
	app, _, mux, admin, member := setupOrderingTest(t)
	if err := app.Store.Update(func(s *State) error {
		for _, a := range []RelayAgent{
			{ID: "ag-a", Name: "A-Node", Address: "8.8.8.8", Capability: "relay", Enabled: true, PortRanges: []PortRange{{Start: 20000, End: 20010}}},
			{ID: "ag-b", Name: "B-Node", Address: "8.8.4.4", Capability: "relay", Enabled: true, PortRanges: []PortRange{{Start: 20000, End: 20010}}},
			{ID: "ag-c", Name: "C-Node", Address: "1.1.1.1", Capability: "relay", Enabled: true, PortRanges: []PortRange{{Start: 20000, End: 20010}}},
			{ID: "ag-arch", Name: "Archived-Node", Address: "1.0.0.1", Capability: "relay", Archived: true, PortRanges: []PortRange{{Start: 20000, End: 20010}}},
		} {
			if err := SaveDoc(s, "relay_agents", a.ID, a); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Non-admin rejected.
	if rec := authedJSON(t, mux, app, member, "PUT", "/api/admin/relay-agents/order", `{"ids":["ag-c","ag-a","ag-b"]}`); rec.Code != 403 {
		t.Fatalf("member reorder status = %d, want 403", rec.Code)
	}
	// Empty, duplicate, and unknown IDs rejected with 400.
	for _, body := range []string{
		`{"ids":[]}`,
		`{"ids":["ag-a","ag-a"]}`,
		`{"ids":["ag-a","missing"]}`,
	} {
		if rec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/relay-agents/order", body); rec.Code != 400 {
			t.Fatalf("invalid body %s status = %d, want 400: %s", body, rec.Code, rec.Body.String())
		}
	}

	// Reorder active nodes only; archived node must be preserved at the tail.
	rec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/relay-agents/order", `{"ids":["ag-c","ag-a","ag-b"]}`)
	if rec.Code != 200 {
		t.Fatalf("reorder status = %d: %s", rec.Code, rec.Body.String())
	}

	getAgentIDs := func(path string) []string {
		r := authedJSON(t, mux, app, admin, "GET", path, "")
		if r.Code != 200 {
			t.Fatalf("GET %s -> %d", path, r.Code)
		}
		var out struct {
			Agents []RelayAgent `json:"agents"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(out.Agents))
		for i, a := range out.Agents {
			ids[i] = a.ID
		}
		return ids
	}

	if got := getAgentIDs("/api/admin/relay-agents"); !slices.Equal(got, []string{"ag-c", "ag-a", "ag-b"}) {
		t.Fatalf("active order = %v, want [ag-c ag-a ag-b]", got)
	}
	if got := getAgentIDs("/api/admin/relay-agents?includeArchived=1"); !slices.Equal(got, []string{"ag-c", "ag-a", "ag-b", "ag-arch"}) {
		t.Fatalf("all order = %v, want [ag-c ag-a ag-b ag-arch]", got)
	}

	// Editing an agent preserves its custom Order.
	editRec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/relay-agents/ag-c", `{"name":"C-Renamed","address":"1.1.1.1","enabled":true,"portRanges":[{"start":20000,"end":20010}]}`)
	if editRec.Code != 200 {
		t.Fatalf("edit status = %d: %s", editRec.Code, editRec.Body.String())
	}
	if got := getAgentIDs("/api/admin/relay-agents"); !slices.Equal(got, []string{"ag-c", "ag-a", "ag-b"}) {
		t.Fatalf("order after edit = %v, want [ag-c ag-a ag-b]", got)
	}

	// Creating a new agent appends it at the end.
	createRec := authedJSON(t, mux, app, admin, "POST", "/api/admin/relay-agents", `{"name":"0-FirstByAlpha","address":"9.9.9.9","enabled":true,"portRanges":[{"start":20000,"end":20010}]}`)
	if createRec.Code != 200 {
		t.Fatalf("create status = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Agent RelayAgent `json:"agent"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if got := getAgentIDs("/api/admin/relay-agents"); !slices.Equal(got, []string{"ag-c", "ag-a", "ag-b", created.Agent.ID}) {
		t.Fatalf("order after create = %v, want [ag-c ag-a ag-b %s]", got, created.Agent.ID)
	}
}

func TestExecutorAndRouteReorderPersistenceAndValidation(t *testing.T) {
	app, _, mux, admin, member := setupOrderingTest(t)
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		for _, e := range []ExecutorRecord{
			{ID: "ex-a", Name: "Exec-A", Status: "active", CreatedAt: now + 1},
			{ID: "ex-b", Name: "Exec-B", Status: "active", CreatedAt: now + 2},
			{ID: "ex-c", Name: "Exec-C", Status: "active", CreatedAt: now + 3},
		} {
			if err := SaveDoc(s, "executors", e.ID, e); err != nil {
				return err
			}
		}
		if err := SaveDoc(s, "relay_agents", "ag-1", RelayAgent{
			ID: "ag-1", Name: "Node-1", Address: "8.8.8.8", Capability: "relay", Enabled: true,
			PortRanges: []PortRange{{Start: 20000, End: 20100}},
		}); err != nil {
			return err
		}
		for _, rt := range []Route{
			{ID: "rt-1", Name: "Route-1", Type: "port_forward", EntryAgentID: "ag-1", EntryAddress: "8.8.8.8", EntryAuto: true, Enabled: true, Level: 1, Order: 1, TrafficMode: "both", TrafficMultiplierPermille: 1000, AddressPreference: "auto"},
			{ID: "rt-2", Name: "Route-2", Type: "port_forward", EntryAgentID: "ag-1", EntryAddress: "8.8.8.8", EntryAuto: true, Enabled: true, Level: 1, Order: 2, TrafficMode: "both", TrafficMultiplierPermille: 1000, AddressPreference: "auto"},
			{ID: "rt-3", Name: "Route-3", Type: "port_forward", EntryAgentID: "ag-1", EntryAddress: "8.8.8.8", EntryAuto: true, Enabled: true, Level: 1, Order: 3, TrafficMode: "both", TrafficMultiplierPermille: 1000, AddressPreference: "auto"},
		} {
			if err := SaveDoc(s, "routes", rt.ID, rt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Executors validation & reorder.
	if rec := authedJSON(t, mux, app, member, "PUT", "/api/admin/executors/order", `{"ids":["ex-c","ex-a","ex-b"]}`); rec.Code != 403 {
		t.Fatalf("member executor reorder = %d, want 403", rec.Code)
	}
	if rec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/executors/order", `{"ids":["ex-a","nope"]}`); rec.Code != 400 {
		t.Fatalf("unknown executor reorder = %d, want 400", rec.Code)
	}
	if rec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/executors/order", `{"ids":["ex-c","ex-a","ex-b"]}`); rec.Code != 200 {
		t.Fatalf("executor reorder = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := authedJSON(t, mux, app, admin, "PATCH", "/api/admin/executors/ex-c", `{"name":"Exec-C-Edited"}`); rec.Code != 200 {
		t.Fatalf("executor edit = %d: %s", rec.Code, rec.Body.String())
	}
	addRec := authedJSON(t, mux, app, admin, "POST", "/api/admin/executors", `{"name":"Exec-D"}`)
	if addRec.Code != 201 {
		t.Fatalf("executor add = %d: %s", addRec.Code, addRec.Body.String())
	}
	var addedExec struct {
		Executor ExecutorRecord `json:"executor"`
	}
	if err := json.Unmarshal(addRec.Body.Bytes(), &addedExec); err != nil {
		t.Fatal(err)
	}
	execListRec := authedJSON(t, mux, app, admin, "GET", "/api/admin/executors", "")
	var execList struct {
		Executors []ExecutorRecord `json:"executors"`
	}
	if err := json.Unmarshal(execListRec.Body.Bytes(), &execList); err != nil {
		t.Fatal(err)
	}
	gotExecIDs := make([]string, len(execList.Executors))
	for i, e := range execList.Executors {
		gotExecIDs[i] = e.ID
	}
	if !slices.Equal(gotExecIDs, []string{"ex-c", "ex-a", "ex-b", addedExec.Executor.ID}) {
		t.Fatalf("executors order = %v, want [ex-c ex-a ex-b %s]", gotExecIDs, addedExec.Executor.ID)
	}

	// Routes validation & reorder (verified on both admin and member endpoints).
	if rec := authedJSON(t, mux, app, member, "PUT", "/api/admin/routes/order", `{"ids":["rt-3","rt-1","rt-2"]}`); rec.Code != 403 {
		t.Fatalf("member route reorder = %d, want 403", rec.Code)
	}
	if rec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/routes/order", `{"ids":["rt-1","rt-1"]}`); rec.Code != 400 {
		t.Fatalf("duplicate route reorder = %d, want 400", rec.Code)
	}
	if rec := authedJSON(t, mux, app, admin, "PUT", "/api/admin/routes/order", `{"ids":["rt-3","rt-1","rt-2"]}`); rec.Code != 200 {
		t.Fatalf("route reorder = %d: %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		user *User
		path string
	}{
		{admin, "/api/admin/routes"},
		{member, "/api/routes"},
	} {
		r := authedJSON(t, mux, app, tc.user, "GET", tc.path, "")
		if r.Code != 200 {
			t.Fatalf("GET %s -> %d: %s", tc.path, r.Code, r.Body.String())
		}
		var out struct {
			Routes []Route `json:"routes"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		got := make([]string, len(out.Routes))
		for i, rt := range out.Routes {
			got[i] = rt.ID
		}
		if !slices.Equal(got, []string{"rt-3", "rt-1", "rt-2"}) {
			t.Fatalf("GET %s order = %v, want [rt-3 rt-1 rt-2]", tc.path, got)
		}
	}
}
