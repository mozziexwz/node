package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// Two registered runtimes under one real control plane. Only the final TCP
// target is a loopback echo service. Advance the grace deadline, not the clock.
func TestRealControlEntryGracePauseRestart(t *testing.T) {
	if os.Getenv("MSBOOST_REAL_ENTRY_GRACE") != "1" {
		t.Skip("isolated real GOST test")
	}
	ifs, e := net.Interfaces()
	if e != nil || os.Geteuid() != 0 || len(ifs) != 1 || ifs[0].Name != "lo" || os.Getenv("MSBOOST_TEST_LOOPBACK_NETNS") != "1" {
		t.Fatal("requires an isolated loopback namespace")
	}
	gost := os.Getenv("GOST_TEST_BINARY")
	file, e := os.Open(gost)
	if e != nil {
		t.Fatal(e)
	}
	hash := sha256.New()
	_, e = io.Copy(hash, file)
	file.Close()
	if e != nil || !filepath.IsAbs(gost) || hex.EncodeToString(hash.Sum(nil)) != "1d8f971e9447cf4114fb1376b85c8c14e840db50ae8dbe895398a34e97c13e08" {
		t.Fatal("expected pinned GOST")
	}
	listen := func() net.Listener {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		return l
	}
	echo := listen()
	defer echo.Close()
	go func() {
		for {
			c, e := echo.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	first, second := listen(), listen()
	ports := []int{first.Addr().(*net.TCPAddr).Port, second.Addr().(*net.TCPAddr).Port}
	first.Close()
	second.Close()
	f := newRelayV2Fixture(t)
	key := f.user.ID + ":route"
	enrollment := []string{commerceID() + commerceID(), commerceID() + commerceID()}
	if e := f.app.Store.Update(func(s *State) error {
		for i, a := range f.agents {
			a.TokenHash, a.EnrollmentHash = "", commerceHash(enrollment[i])
			a.EnrollmentExpires = time.Now().Add(10 * time.Minute).UnixMilli()
			a.PortRanges = []PortRange{{Start: ports[i], End: ports[i]}}
			if e := SaveDoc(s, "relay_agents", a.ID, a); e != nil {
				return e
			}
		}
		old := f.agents[0]
		route := Route{ID: "route", Name: "Grace", Type: "port_forward", EntryAgentID: old.ID, EntryAddress: old.Address, EntryAddresses: []string{old.Address}, Enabled: true, RateMbps: 5, Level: 1}
		if e := SaveDoc(s, "routes", route.ID, route); e != nil {
			return e
		}
		r, _ := LoadDoc[UserRule](s, "user_rules", key)
		r.Segments = r.Segments[:1]
		r.EntryAddress, r.EntryPort = old.Address, ports[0]
		r.Segments[0].Runtime.ListenPort = ports[0]
		r.Segments[0].Runtime.Targets = []string{echo.Addr().String()}
		return SaveDoc(s, "user_rules", key, r)
	}); e != nil {
		t.Fatal(e)
	}
	var offline atomic.Bool
	handler := f.app.Authenticate(f.mux)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.StartRelay(ctx)
	var stop [2]func()
	var dirs [2]string
	for i := range dirs {
		dir, e := os.MkdirTemp("", "gr-")
		if e != nil {
			t.Fatal(e)
		}
		dirs[i] = dir
		defer os.RemoveAll(dir)
	}
	defer func() {
		for _, fn := range stop {
			if fn != nil {
				fn()
			}
		}
	}()
	start := func(i int) {
		child, end := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- relayruntime.Run(child, relayruntime.Config{ServerURL: server.URL, EnrollmentToken: enrollment[i], StateDir: dirs[i], GostBinary: gost, OfflinePolicy: relayruntime.KeepLast})
		}()
		stop[i] = func() {
			stop[i] = nil
			end()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("node %d: %v", i, err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("shutdown timeout")
			}
		}
	}
	poll := func(label string, ready func(UserRule) bool) {
		t.Helper()
		var r UserRule
		for deadline := time.Now().Add(42 * time.Second); time.Now().Before(deadline); {
			if e := f.app.Store.View(func(s *State) error { r, _ = LoadDoc[UserRule](s, "user_rules", key); return nil }); e != nil {
				t.Fatal(e)
			}
			if ready(r) {
				t.Log("verified", label)
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("timeout %s: state=%s retiring=%d migration=%v", label, r.State, len(r.RetiringSegments), r.Migration != nil)
	}
	probe := func(i int) bool {
		c, e := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", ports[i]), time.Second)
		if e != nil {
			return false
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		payload := []byte("entry-grace")
		if _, e = c.Write(payload); e != nil {
			return false
		}
		got := make([]byte, len(payload))
		_, e = io.ReadFull(c, got)
		return e == nil && bytes.Equal(got, payload)
	}
	pause := func(on bool) {
		w := commerceTestRequest(f.mux, f.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": on})
		if w.Code != 200 {
			t.Fatalf("pause=%v: %d %s", on, w.Code, w.Body.String())
		}
	}
	start(0)
	start(1)
	poll("old entry", func(r UserRule) bool {
		var registered bool
		_ = f.app.Store.View(func(s *State) error {
			a, _ := LoadDoc[RelayAgent](s, "relay_agents", f.agents[1].ID)
			registered = a.ProtocolVersion == 2 && a.TokenHash != ""
			return nil
		})
		return registered && r.State == "active" && probe(0)
	})
	f.confirmRoute(t, "route", func(p map[string]any) {
		p["entryAgentId"] = f.agents[1].ID
		p["entryAddress"] = f.agents[1].Address
		p["entryAddresses"] = []string{f.agents[1].Address}
		p["graceHours"] = 48
	})
	both := func(r UserRule) bool {
		return len(r.RetiringSegments) == 1 && r.RetiringSegments[0].GraceUntil > time.Now().UnixMilli() && r.State == "active" && probe(0) && probe(1)
	}
	poll("two live entries", both)
	pause(true)
	poll("both stopped", func(r UserRule) bool {
		return r.State == "paused" && len(r.RetiringSegments) == 1 && r.RetiringSegments[0].AckState == "stopped" && r.Segments[0].AckState == "stopped" && !probe(0) && !probe(1)
	})
	offline.Store(true)
	stop[0]()
	stop[1]()
	start(0)
	start(1)
	for n := 0; n < 12; n++ {
		time.Sleep(500 * time.Millisecond)
		if probe(0) || probe(1) {
			t.Fatal("paused listener reopened offline")
		}
	}
	offline.Store(false)
	pause(false)
	poll("both resumed in grace", both)
	offline.Store(true)
	stop[0]()
	stop[1]()
	start(0)
	start(1)
	poll("both restarted from durable state offline", both)
	offline.Store(false)
	if e := f.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[UserRule](s, "user_rules", key)
		r.RetiringSegments[0].GraceUntil = time.Now().Add(-time.Second).UnixMilli()
		return SaveDoc(s, "user_rules", key, r)
	}); e != nil {
		t.Fatal(e)
	}
	poll("only new entry after grace and revoke acknowledgement", func(r UserRule) bool { return len(r.RetiringSegments) == 0 && !probe(0) && probe(1) })
}
