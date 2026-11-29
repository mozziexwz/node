package executor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGostDownloadMirrorValidation(t *testing.T) {
	for _, good := range []string{"https://cdn.gh-proxy.org/", "https://ghfast.top/", "https://mirror.example.com:8443/"} {
		if err := ValidGostMirror(good); err != nil {
			t.Fatalf("rejected %s: %v", good, err)
		}
	}
	for _, bad := range []string{"http://cdn.gh-proxy.org/", "https://cdn.gh-proxy.org", "https://cdn.gh-proxy.org/path/", "https://user@cdn.gh-proxy.org/", "https://cdn.gh-proxy.org/?q=1", "https://cdn.gh-proxy.org/#x", "https://1.2.3.4/", "https://cdn.gh-proxy.org/\n", "https://cdn.gh-proxy.org/'", "https://$(id).org/", "https://a;b.org/", "https://CDN.gh-proxy.org/", "https://cdn.gh-proxy.org:0/", "https://cdn.gh-proxy.org:99999/", "https://localhost/", ""} {
		if ValidGostMirror(bad) == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := NormalizeGostMirrors(make([]string, MaxGostMirrors+1)); err == nil {
		t.Fatal("accepted more than ten mirrors")
	}
	if _, err := NormalizeGostMirrors([]string{"https://ghfast.top/", "https://ghfast.top/"}); err == nil {
		t.Fatal("accepted duplicates")
	}
	if got := gostMirrorsFor(Job{}); strings.Join(got, ",") != strings.Join(DefaultGostMirrors, ",") {
		t.Fatalf("defaults: %v", got)
	}
	for _, s := range []string{"cache", "direct", "push", "mirror:ghfast.top", "mirror:mirror.example.com:8443"} {
		if !ValidGostSource(s) {
			t.Fatalf("source %s refused", s)
		}
	}
	if ValidGostSource("mirror:evil host") || ValidGostSource("elsewhere") {
		t.Fatal("unknown source accepted")
	}
}

func TestGostDownloadReportParsing(t *testing.T) {
	mirrors := []string{"https://cdn.gh-proxy.org/", "https://ghfast.top/"}
	out := []byte("noise\nMSBOOST_GOST_ATTEMPTS=direct:slow,m1:sha,m2:ok,m9:ok,evil:ok,direct:weird\nMSBOOST_GOST_MS=1234\nMSBOOST_GOST_SOURCE=mirror:2\n")
	attempts := parseGostAttempts(out, mirrors)
	want := []GostAttempt{{"direct", "slow"}, {"mirror:cdn.gh-proxy.org", "sha"}, {"mirror:ghfast.top", "ok"}}
	if len(attempts) != len(want) {
		t.Fatalf("attempts %+v", attempts)
	}
	for i := range want {
		if attempts[i] != want[i] {
			t.Fatalf("attempt %d: %+v", i, attempts[i])
		}
	}
	if parseGostSource(out, mirrors) != "mirror:ghfast.top" || gostDuration(out) != 1234 {
		t.Fatalf("source %q duration %d", parseGostSource(out, mirrors), gostDuration(out))
	}
	if parseGostSource([]byte("MSBOOST_GOST_SOURCE=mirror:7\n"), mirrors) != "" {
		t.Fatal("out-of-range mirror accepted")
	}
	for _, flag := range []string{"--proto '=https'", "--proto-redir '=https'", "--tlsv1.2", "--speed-limit 153600 --speed-time 8", "--connect-timeout"} {
		if !strings.Contains(relayInstallScript, flag) && !strings.Contains(relayGostScript, flag) && !strings.Contains(relayGostScript, "8 153600 8 40 direct") {
			t.Fatalf("script lacks %s", flag)
		}
	}
	if !strings.Contains(relayGostScript, "gost_fetch \"$gost_url\" 8 153600 8 40 direct") || !strings.Contains(relayGostScript, "8 102400 8 60") || !strings.Contains(relayGostScript, "10 32768 15 150") {
		t.Fatal("tiered low-speed cut-offs missing")
	}
	if !strings.Contains(relayGostScript, "--proto-redir '=https'") {
		t.Fatal("mirrors may redirect to plain HTTP")
	}
}

func gostFixtureArchive(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "gost", Mode: 0755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// The download stage runs against a fake curl in PATH; no network is used.
func TestGostDownloadScriptSources(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bash, stat -c and od behaviour are checked on Linux CI")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	binaryData, err := os.ReadFile("/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	binSum := sha256.Sum256(binaryData)
	binDigest := hex.EncodeToString(binSum[:])
	good := gostFixtureArchive(t, binaryData)
	sum := sha256.Sum256(good)
	digest := hex.EncodeToString(sum[:])
	mirrors := "https://m1.example/\nhttps://m2.example/"
	type scenario struct {
		name      string
		behaviour map[string]string // URL host -> ok|html|slow|http
		cache     string            // "", valid, tampered, symlink
		binSHA    string
		fallback  bool
		staged    string // "", good, bad
		wantCode  string
		wantSrc   string
		wantTries string
		wantCurl  bool
	}
	cases := []scenario{
		{name: "cache hit skips curl", behaviour: map[string]string{}, cache: "valid", binSHA: binDigest, wantSrc: "cache"},
		{name: "tampered cache refuses", behaviour: map[string]string{"github.com": "ok"}, cache: "tampered", binSHA: binDigest, wantCode: "ownership_failed"},
		{name: "symlink cache refuses", behaviour: map[string]string{"github.com": "ok"}, cache: "symlink", binSHA: binDigest, wantCode: "ownership_failed"},
		{name: "direct", behaviour: map[string]string{"github.com": "ok"}, binSHA: binDigest, wantSrc: "direct", wantTries: "direct:ok", wantCurl: true},
		{name: "empty binary digest keeps old flow", behaviour: map[string]string{"github.com": "ok"}, cache: "valid", wantSrc: "direct", wantTries: "direct:ok", wantCurl: true},
		{name: "slow direct then fake mirror then good mirror", behaviour: map[string]string{"github.com": "slow", "m1.example": "html", "m2.example": "ok"}, binSHA: binDigest, wantSrc: "mirror:2", wantTries: "direct:slow,m1:sha,m2:ok", wantCurl: true},
		{name: "all sources fail", behaviour: map[string]string{"github.com": "http", "m1.example": "slow", "m2.example": "html"}, wantCode: "download_failed", wantTries: "direct:http,m1:slow,m2:sha", wantCurl: true},
		{name: "fallback requested", behaviour: map[string]string{"github.com": "slow"}, fallback: true, wantTries: "direct:slow", wantCurl: true},
		{name: "pushed archive consumed", behaviour: map[string]string{}, staged: "good", binSHA: binDigest, wantSrc: "push"},
		{name: "bad pushed archive falls to mirrors", behaviour: map[string]string{"m1.example": "ok"}, staged: "bad", wantSrc: "mirror:1", wantTries: "push:sha,m1:ok", wantCurl: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			managed := filepath.Join(root, "usr", "local", "libexec", "msboost-free")
			if err := os.MkdirAll(managed, 0755); err != nil {
				t.Fatal(err)
			}
			fixtures := filepath.Join(root, "fixtures")
			bin := filepath.Join(root, "bin")
			for _, dir := range []string{fixtures, bin} {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			_ = os.WriteFile(filepath.Join(fixtures, "ok"), good, 0600)
			_ = os.WriteFile(filepath.Join(fixtures, "html"), []byte("<html>blocked</html>"), 0600)
			calls := filepath.Join(root, "curl-calls")
			var rules strings.Builder
			for host, behaviour := range tc.behaviour {
				rules.WriteString(host + " " + behaviour + "\n")
			}
			_ = os.WriteFile(filepath.Join(root, "rules"), []byte(rules.String()), 0600)
			fakeCurl := "#!/bin/bash\nurl=''; out=''\nwhile [ $# -gt 0 ]; do case \"$1\" in -o) out=$2; shift 2;; https://*) url=$1; shift;; *) shift;; esac; done\n" +
				"printf '%s\\n' \"$url\" >> " + calls + "\n" +
				"host=${url#https://}; host=${host%%/*}\n" +
				"mode=$(awk -v h=\"$host\" '$1==h {print $2}' " + filepath.Join(root, "rules") + ")\n" +
				"case \"$mode\" in ok) cp " + filepath.Join(fixtures, "ok") + " \"$out\";; html) cp " + filepath.Join(fixtures, "html") + " \"$out\";; slow) echo 'curl: (28) Operation too slow. Less than 153600 bytes/sec transferred' >&2; exit 28;; http) echo 'curl: (22) The requested URL returned error: 502' >&2; exit 22;; *) exit 6;; esac\n"
			if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(fakeCurl), 0755); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(managed, "gost-"+digest)
			switch tc.cache {
			case "valid":
				_ = os.WriteFile(binary, binaryData, 0755)
			case "tampered":
				_ = os.WriteFile(binary, []byte("third-party"), 0755)
			case "symlink":
				_ = os.Symlink("/bin/true", binary)
			}
			staged := filepath.Join(managed, ".push-task.tar.gz")
			switch tc.staged {
			case "good":
				_ = os.WriteFile(staged, good, 0600)
			case "bad":
				_ = os.WriteFile(staged, []byte("tampered"), 0600)
			}
			flag := func(v bool) string {
				if v {
					return "1"
				}
				return "0"
			}
			script := "set -Eeuo pipefail\numask 077\n" + diagnosticPrelude + relayStageScript +
				"\ntrap 'rm -rf -- \"$work\"' EXIT\n" +
				encodedAssignment("gost_url", "https://github.com/go-gost/gost/releases/download/v3.3.0/gost.tar.gz") + encodedAssignment("gost_sha", digest) + encodedAssignment("gost_bin_sha", tc.binSHA) + encodedAssignment("gost_mirrors", mirrors) + encodedAssignment("task_id", "task") +
				encodedAssignment("use_staged", flag(tc.staged != "")) + encodedAssignment("skip_direct", flag(tc.staged != "")) + encodedAssignment("allow_fallback", flag(tc.fallback)) +
				"msboost_phase=download\n" + relayGostScript +
				"if [ \"$gost_source\" = cache ]; then \"$binary\" -V >/dev/null || true; else\n" + relayBinaryScript + "fi\nprintf 'STAGE_DONE=1\\n'\n"
			script = strings.ReplaceAll(script, "/usr", root+"/usr")
			script = strings.ReplaceAll(script, `" = 0 ]`, `" = `+strconv.Itoa(os.Getuid())+` ]`)
			cmd := exec.Command(bash, "-s")
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			cmd.Stdin = strings.NewReader(script)
			out, err := cmd.CombinedOutput()
			called, _ := os.ReadFile(calls)
			if tc.wantCurl != (len(called) > 0) {
				t.Fatalf("curl called=%v: %s", len(called) > 0, called)
			}
			if tc.wantTries != "" && marker(out, "MSBOOST_GOST_ATTEMPTS") != tc.wantTries {
				t.Fatalf("attempts %q, want %q\n%s", marker(out, "MSBOOST_GOST_ATTEMPTS"), tc.wantTries, out)
			}
			if tc.wantCode != "" {
				if err == nil || remoteDiagnostic(err, out, "relay").Code != tc.wantCode {
					t.Fatalf("want %s, got %v %s", tc.wantCode, err, out)
				}
				if tc.cache == "tampered" {
					if data, _ := os.ReadFile(binary); string(data) != "third-party" {
						t.Fatal("tampered shared binary was overwritten")
					}
				}
				return
			}
			if tc.fallback {
				if err != nil || marker(out, "MSBOOST_NEED_FALLBACK") != "1" || marker(out, "STAGE_DONE") != "" {
					t.Fatalf("fallback: %v %s", err, out)
				}
				return
			}
			if err != nil || marker(out, "MSBOOST_GOST_SOURCE") != tc.wantSrc || marker(out, "STAGE_DONE") != "1" {
				t.Fatalf("source %q want %q: %v\n%s", marker(out, "MSBOOST_GOST_SOURCE"), tc.wantSrc, err, out)
			}
			if _, err := os.Stat(staged); tc.staged != "" && err == nil {
				t.Fatal("pushed archive left behind")
			}
		})
	}
}

// pushRemote fakes stage one, the push and stage two.
type pushRemote struct {
	mu       sync.Mutex
	scripts  []string
	received []byte
	push     string // MSBOOST_PUSH answer
	block    chan struct{}
	running  atomic.Int32
	peak     atomic.Int32
}

func decodedAssignment(script, name string) string {
	start := strings.Index(script, name+"=$(printf '%s' '")
	if start < 0 {
		return ""
	}
	rest := script[start+len(name+"=$(printf '%s' '"):]
	value, _, _ := strings.Cut(rest, "'")
	data, _ := base64.StdEncoding.DecodeString(value)
	return string(data)
}

func (p *pushRemote) Run(_ context.Context, s SSH, script string) ([]byte, error) {
	p.mu.Lock()
	p.scripts = append(p.scripts, script)
	p.mu.Unlock()
	switch {
	case script == "uname -m\n":
		return []byte("x86_64\n"), nil
	case strings.Contains(script, gostStagedCleanup):
		return nil, nil
	case decodedAssignment(script, "allow_fallback") == "1":
		return []byte("MSBOOST_GOST_ATTEMPTS=direct:slow\nMSBOOST_GOST_MS=8000\nMSBOOST_NEED_FALLBACK=1\n"), nil
	case decodedAssignment(script, "use_staged") == "1":
		return []byte("MSBOOST_GOST_ATTEMPTS=\nMSBOOST_GOST_MS=900\nMSBOOST_GOST_SOURCE=push\nMSBOOST_RELAY_PORT=23456\nMSBOOST_RELAY_UDP=0\nMSBOOST_BBR=enabled\n"), nil
	default:
		return []byte("MSBOOST_GOST_ATTEMPTS=m1:ok\nMSBOOST_GOST_MS=3000\nMSBOOST_GOST_SOURCE=mirror:1\nMSBOOST_RELAY_PORT=23457\nMSBOOST_RELAY_UDP=0\nMSBOOST_BBR=enabled\n"), nil
	}
}

func (p *pushRemote) Probe(context.Context, string, int) (string, string, error) {
	return "", "", nil
}

func (p *pushRemote) RunWithStdin(ctx context.Context, s SSH, script string, stdin io.Reader) ([]byte, error) {
	n := p.running.Add(1)
	defer p.running.Add(-1)
	for {
		peak := p.peak.Load()
		if n <= peak || p.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	data, _ := io.ReadAll(stdin)
	p.mu.Lock()
	p.received = data
	p.mu.Unlock()
	return []byte("MSBOOST_PUSH=" + p.push + "\n"), nil
}

func pushEngine(t *testing.T, remote Remote) (*Engine, []byte) {
	t.Helper()
	archive := []byte("pinned-gost-archive-fixture")
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gost-"+digest+".tar.gz"), archive, 0600); err != nil {
		t.Fatal(err)
	}
	return &Engine{Remote: remote, GostAMD64URL: "https://github.com/go-gost/gost/releases/download/v3.3.0/gost_3.3.0_linux_amd64.tar.gz", GostAMD64SHA256: digest, GostCache: NewGostCache(dir)}, archive
}

func TestExecutorPushTwoStageFlow(t *testing.T) {
	remote := &pushRemote{push: "ok"}
	e, archive := pushEngine(t, remote)
	job := Job{ID: "push-job", RelayPush: true, GostReport: true}
	port, _, _, report, err := e.installRelay(context.Background(), job, testSSH("8.8.8.8"), "1.1.1.1", 23456, "push-jobr", 0, nil, 0, false)
	if err != nil || port != 23456 {
		t.Fatalf("install: %d %v", port, err)
	}
	if !bytes.Equal(remote.received, archive) {
		t.Fatal("pushed bytes differ from the verified cache")
	}
	if report == nil || report.Source != "push" || len(report.Attempts) != 2 || report.Attempts[0] != (GostAttempt{"direct", "slow"}) || report.Attempts[1] != (GostAttempt{"push", "ok"}) || report.DurationMs < 8900 {
		t.Fatalf("report %+v", report)
	}
	last := remote.scripts[len(remote.scripts)-1]
	if decodedAssignment(last, "use_staged") != "1" || decodedAssignment(last, "skip_direct") != "1" || decodedAssignment(last, "allow_fallback") != "0" {
		t.Fatal("second stage did not consume the pushed archive")
	}
	for _, script := range remote.scripts {
		if strings.Contains(script, base64.StdEncoding.EncodeToString(archive)) {
			t.Fatal("archive travelled inside a script")
		}
	}
	// A failed push removes the staged file and falls back to the mirrors.
	remote = &pushRemote{push: "sha"}
	e, _ = pushEngine(t, remote)
	_, _, _, report, err = e.installRelay(context.Background(), job, testSSH("8.8.8.8"), "1.1.1.1", 23456, "push-jobr", 0, nil, 0, false)
	if err != nil || report.Source != "mirror:cdn.gh-proxy.org" || report.Attempts[1] != (GostAttempt{"push", "sha"}) {
		t.Fatalf("failed push: %+v %v", report, err)
	}
	cleaned := false
	for _, script := range remote.scripts {
		cleaned = cleaned || strings.Contains(script, gostStagedCleanup)
	}
	last = remote.scripts[len(remote.scripts)-1]
	if !cleaned || decodedAssignment(last, "use_staged") != "0" || decodedAssignment(last, "skip_direct") != "1" {
		t.Fatal("failed push did not clean up and fall back")
	}
	// Push not enabled for this executor: one session, no fallback marker.
	remote = &pushRemote{push: "ok"}
	e, _ = pushEngine(t, remote)
	_, _, _, report, err = e.installRelay(context.Background(), Job{ID: "plain"}, testSSH("8.8.8.8"), "1.1.1.1", 23456, "plainr", 0, nil, 0, false)
	if err != nil || report != nil || len(remote.scripts) != 2 || decodedAssignment(remote.scripts[1], "allow_fallback") != "0" || remote.received != nil {
		t.Fatalf("without push: scripts=%d report=%+v err=%v", len(remote.scripts), report, err)
	}
	if decodedAssignment(remote.scripts[1], "gost_mirrors") != strings.Join(DefaultGostMirrors, "\n") {
		t.Fatal("default mirrors not passed")
	}
	// A local-edition engine without a cache never pushes.
	remote = &pushRemote{push: "ok"}
	e, _ = pushEngine(t, remote)
	e.GostCache = nil
	if _, _, _, _, err = e.installRelay(context.Background(), job, testSSH("8.8.8.8"), "1.1.1.1", 23456, "localr", 0, nil, 0, false); err != nil || decodedAssignment(remote.scripts[1], "allow_fallback") != "0" {
		t.Fatal("engine without a cache asked for a push")
	}
}

type countingTransport struct {
	calls atomic.Int32
	body  []byte
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	time.Sleep(20 * time.Millisecond)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(c.body)), Header: http.Header{}, Request: r}, nil
}

func TestExecutorPushConcurrencyAndCache(t *testing.T) {
	archive := []byte("downloaded-pinned-archive")
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	cache := NewGostCache(t.TempDir())
	transport := &countingTransport{body: archive}
	cache.client = &http.Client{Transport: transport}
	source := "https://github.com/go-gost/gost/releases/download/v3.3.0/gost_3.3.0_linux_amd64.tar.gz"
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path, err := cache.Archive(context.Background(), source, digest)
			if err != nil {
				t.Error(err)
				return
			}
			if data, _ := os.ReadFile(path); !bytes.Equal(data, archive) {
				t.Error("partial archive read")
			}
		}()
	}
	wg.Wait()
	if transport.calls.Load() != 1 {
		t.Fatalf("archive downloaded %d times", transport.calls.Load())
	}
	if tmp, _ := filepath.Glob(filepath.Join(cache.dir, ".gost-*")); len(tmp) != 0 {
		t.Fatal("temporary download left behind")
	}
	// A wrong digest is never cached.
	bad := NewGostCache(t.TempDir())
	bad.client = &http.Client{Transport: &countingTransport{body: []byte("other")}}
	if _, err := bad.Archive(context.Background(), source, digest); err == nil {
		t.Fatal("mismatched download cached")
	}
	// At most three pushes stream at once.
	remote := &pushRemote{push: "ok", block: make(chan struct{})}
	e, _ := pushEngine(t, remote)
	results := make(chan string, 6)
	for i := 0; i < 6; i++ {
		go func(i int) {
			results <- e.pushGost(context.Background(), testSSH("8.8.8.8"), "task"+strconv.Itoa(i), e.GostAMD64URL, e.GostAMD64SHA256)
		}(i)
	}
	time.Sleep(200 * time.Millisecond)
	if peak := remote.peak.Load(); peak != 3 {
		t.Fatalf("concurrent pushes: %d", peak)
	}
	close(remote.block)
	for i := 0; i < 6; i++ {
		if got := <-results; got != "ok" {
			t.Fatalf("push result %s", got)
		}
	}
}
