package executor

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GOST acquisition on a customer relay, fastest first: reuse the cached
// binary, download from GitHub with a low-speed cut-off, receive the
// executor's own cached archive over the existing SSH connection, then try
// public acceleration prefixes. Every source is checked against the pinned
// archive SHA-256; nothing unchecked is ever extracted or executed.

// DefaultGostMirrors are used when the administrator configured none.
var DefaultGostMirrors = []string{"https://cdn.gh-proxy.org/", "https://hk.gh-proxy.org/", "https://edgeone.gh-proxy.org/", "https://ghfast.top/"}

const (
	MaxGostMirrors = 10
	// GostAccelerateHeader declares mirror probing; older executors never
	// receive a probe task.
	GostAccelerateHeader     = "X-MSBOOST-Gost-Accelerate"
	GostAccelerateCapability = "gost_accelerate_v1"
	gostPushTimeout          = 90 * time.Second
	gostPushConcurrency      = 3
	gostArchiveLimit         = 64 << 20
)

var gostHostPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ValidGostMirror accepts exactly https://<host>[:port]/ with a lowercase DNS
// host: no path, credentials, query, fragment, whitespace or quotes.
func ValidGostMirror(prefix string) error {
	invalid := errors.New("加速前缀须为 https://域名[:端口]/ 形式")
	if len(prefix) > 200 || !strings.HasPrefix(prefix, "https://") || !strings.HasSuffix(prefix, "/") || strings.ContainsAny(prefix, " \t\r\n\"'`\\$;|&<>(){}[]") {
		return invalid
	}
	u, err := url.Parse(prefix)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Path != "/" || u.String() != prefix {
		return invalid
	}
	host, port := u.Hostname(), u.Port()
	if !gostHostPattern.MatchString(host) || net.ParseIP(host) != nil {
		return invalid
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return invalid
		}
	}
	return nil
}

// NormalizeGostMirrors validates an ordered list; an empty list means the
// built-in defaults at execution time.
func NormalizeGostMirrors(list []string) ([]string, error) {
	if len(list) > MaxGostMirrors {
		return nil, fmt.Errorf("最多 %d 个加速前缀", MaxGostMirrors)
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		item = strings.TrimSpace(item)
		if err := ValidGostMirror(item); err != nil {
			return nil, err
		}
		for _, seen := range out {
			if seen == item {
				return nil, errors.New("加速前缀不能重复")
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func gostMirrorsFor(job Job) []string {
	if mirrors, err := NormalizeGostMirrors(job.GostMirrors); err == nil && len(mirrors) > 0 {
		return mirrors
	}
	return DefaultGostMirrors
}

// GostMirrorHost names a mirror in reports.
func GostMirrorHost(prefix string) string {
	u, err := url.Parse(prefix)
	if err != nil {
		return ""
	}
	return u.Host
}

// GostAttempt is one source tried; Result is a closed vocabulary.
type GostAttempt struct {
	Source string `json:"source"`
	Result string `json:"result"`
}

// GostDownloadReport tells how a relay obtained GOST. It carries no address,
// password or configuration.
type GostDownloadReport struct {
	Source     string        `json:"source"`
	Attempts   []GostAttempt `json:"attempts,omitempty"`
	DurationMs int64         `json:"durationMs"`
}

var gostAttemptResults = map[string]bool{"ok": true, "timeout": true, "slow": true, "http": true, "sha": true, "err": true}

// ValidGostSource accepts cache, direct, push or mirror:<host>.
func ValidGostSource(source string) bool {
	switch source {
	case "cache", "direct", "push":
		return true
	}
	host, ok := strings.CutPrefix(source, "mirror:")
	return ok && ValidGostMirror("https://"+host+"/") == nil
}

func ValidGostAttemptResult(result string) bool { return gostAttemptResults[result] }

// gostRemoteName maps the remote script's fixed names back to sources.
func gostRemoteName(name string, mirrors []string) string {
	switch name {
	case "cache", "direct", "push":
		return name
	}
	if index, ok := strings.CutPrefix(name, "m"); ok {
		if n, err := strconv.Atoi(index); err == nil && n >= 1 && n <= len(mirrors) && strconv.Itoa(n) == index {
			return "mirror:" + GostMirrorHost(mirrors[n-1])
		}
	}
	if index, ok := strings.CutPrefix(name, "mirror:"); ok {
		return gostRemoteName("m"+index, mirrors)
	}
	return ""
}

func parseGostAttempts(out []byte, mirrors []string) []GostAttempt {
	var attempts []GostAttempt
	for _, item := range strings.Split(marker(out, "MSBOOST_GOST_ATTEMPTS"), ",") {
		name, result, ok := strings.Cut(item, ":")
		source := gostRemoteName(name, mirrors)
		if ok && source != "" && gostAttemptResults[result] && len(attempts) < 2*MaxGostMirrors+4 {
			attempts = append(attempts, GostAttempt{Source: source, Result: result})
		}
	}
	return attempts
}

func parseGostSource(out []byte, mirrors []string) string {
	return gostRemoteName(marker(out, "MSBOOST_GOST_SOURCE"), mirrors)
}

func gostDuration(out []byte) int64 {
	ms, err := strconv.ParseInt(marker(out, "MSBOOST_GOST_MS"), 10, 64)
	if err != nil || ms < 0 || ms > int64(time.Hour/time.Millisecond) {
		return 0
	}
	return ms
}

// StreamRemote can bind a reader to a remote command's standard input. The
// binary never travels inside the script text.
type StreamRemote interface {
	RunWithStdin(ctx context.Context, s SSH, script string, stdin io.Reader) ([]byte, error)
}

// GostCacheDir is MSBOOST_GOST_CACHE_DIR, else systemd's CACHE_DIRECTORY,
// else a private temporary directory (PrivateTmp on older units).
func GostCacheDir() string {
	if dir := os.Getenv("MSBOOST_GOST_CACHE_DIR"); dir != "" {
		return dir
	}
	if dir := os.Getenv("CACHE_DIRECTORY"); dir != "" {
		first, _, _ := strings.Cut(dir, ":")
		return filepath.Join(first, "gost-cache")
	}
	return filepath.Join(os.TempDir(), "msboost-gost-cache")
}

// GostCache keeps the pinned archives on the executor for SSH pushes. It is
// shared by all slots: downloads are locked per digest and published by an
// atomic rename, and at most three pushes run at once.
type GostCache struct {
	dir    string
	client *http.Client
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	slots  chan struct{}
}

func NewGostCache(dir string) *GostCache {
	return &GostCache{dir: dir, client: &http.Client{Timeout: 5 * time.Minute, CheckRedirect: httpsOnlyRedirect, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}, locks: map[string]*sync.Mutex{}, slots: make(chan struct{}, gostPushConcurrency)}
}

func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" || len(via) > 5 {
		return errors.New("redirect refused")
	}
	return nil
}

func (c *GostCache) lock(digest string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks[digest] == nil {
		c.locks[digest] = &sync.Mutex{}
	}
	return c.locks[digest]
}

func gostFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, gostArchiveLimit+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Archive returns a verified local copy of the pinned archive, downloading
// it once if needed.
func (c *GostCache) Archive(ctx context.Context, source, digest string) (string, error) {
	if !validSHA(digest) || !strings.HasPrefix(source, "https://github.com/go-gost/gost/releases/download/v") {
		return "", errors.New("invalid pinned archive")
	}
	l := c.lock(digest)
	l.Lock()
	defer l.Unlock()
	path := filepath.Join(c.dir, "gost-"+digest+".tar.gz")
	if sum, err := gostFileSHA256(path); err == nil && sum == digest {
		return path, nil
	}
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("archive download status %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(c.dir, ".gost-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, gostArchiveLimit+1))
	if err == nil && n > gostArchiveLimit {
		err = errors.New("archive too large")
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != digest {
		err = errors.New("archive digest mismatch")
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0600)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return "", err
	}
	return path, nil
}

var errGostPushUnavailable = errors.New("push unavailable")

// pushScript receives the archive on standard input into a private file in
// the managed directory, checks it, and only then names it for stage two.
const gostPushScript = `set -Eeuo pipefail
umask 077
managed=/usr/local/libexec/msboost-free
for path in /usr /usr/local /usr/local/libexec "$managed"; do
  if [ -L "$path" ]; then printf 'MSBOOST_PUSH=ownership\n'; exit 1; fi
  if [ -e "$path" ]; then
    [ -d "$path" ] && [ "$(stat -c %u -- "$path")" = 0 ] || { printf 'MSBOOST_PUSH=ownership\n'; exit 1; }
    mode=$(stat -c %a -- "$path")
    (( (8#$mode & 022) == 0 )) || { printf 'MSBOOST_PUSH=ownership\n'; exit 1; }
  fi
done
install -d -m 0755 -- "$managed"
staged="$managed/.push-${task_id}.tar.gz"
tmp=$(mktemp "$managed/.push-${task_id}.XXXXXX")
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"
if ! printf '%s  %s\n' "$gost_sha" "$tmp" | sha256sum -c - >/dev/null 2>&1; then
  printf 'MSBOOST_PUSH=sha\n'
  exit 1
fi
chmod 0600 -- "$tmp"
rm -f -- "$staged"
mv -T -- "$tmp" "$staged"
printf 'MSBOOST_PUSH=ok\n'
`

// gostStagedCleanup removes any archive left by a failed or timed-out push.
const gostStagedCleanup = `set -e
managed=/usr/local/libexec/msboost-free
[ ! -L "$managed" ] || exit 0
rm -f -- "$managed/.push-${task_id}".*
`

// pushGost streams the executor's verified local archive to the relay. The
// result is "ok" or a closed failure word for the report.
func (e *Engine) pushGost(ctx context.Context, s SSH, taskID, source, digest string) string {
	stream, ok := e.Remote.(StreamRemote)
	if !ok || e.GostCache == nil {
		return "err"
	}
	pushCtx, cancel := context.WithTimeout(ctx, gostPushTimeout)
	defer cancel()
	path, err := e.GostCache.Archive(pushCtx, source, digest)
	if err != nil {
		return "err"
	}
	select {
	case e.GostCache.slots <- struct{}{}:
		defer func() { <-e.GostCache.slots }()
	case <-pushCtx.Done():
		return "timeout"
	}
	// Check the cached file again right before it leaves the executor.
	if sum, err := gostFileSHA256(path); err != nil || sum != digest {
		return "sha"
	}
	f, err := os.Open(path)
	if err != nil {
		return "err"
	}
	defer f.Close()
	script := encodedAssignment("task_id", taskID) + encodedAssignment("gost_sha", digest) + gostPushScript
	out, err := stream.RunWithStdin(pushCtx, s, script, f)
	switch {
	case marker(out, "MSBOOST_PUSH") == "ok" && err == nil:
		return "ok"
	case marker(out, "MSBOOST_PUSH") == "sha":
		return "sha"
	case pushCtx.Err() != nil:
		return "timeout"
	}
	return "err"
}

func (e *Engine) removeStagedGost(ctx context.Context, s SSH, taskID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	_, _ = e.Remote.Run(cleanupCtx, s, encodedAssignment("task_id", taskID)+gostStagedCleanup)
}

// MirrorProbeResult is one mirror's liveness from this executor's view.
type MirrorProbeResult struct {
	Mirror string `json:"mirror"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"`
	Ms     int64  `json:"ms"`
	Reason string `json:"reason,omitempty"`
}

// probeGostMirrors requests the first kilobyte of the pinned amd64 archive
// through each mirror over HTTPS only.
func (e *Engine) probeGostMirrors(ctx context.Context, job Job, r Result) Result {
	source := e.GostAMD64URL
	if !strings.HasPrefix(source, "https://github.com/go-gost/gost/releases/download/v") {
		return failed(r, "validate", "执行机缺少固定版本下载配置")
	}
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: httpsOnlyRedirect, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}
	r.MirrorProbe = append(r.MirrorProbe, probeMirrorBatch(ctx, client, gostMirrorsFor(job), source)...)
	r.State, r.Phase, r.Message = "succeeded", "complete", "已完成加速站点测试"
	return r
}

func probeMirrorBatch(ctx context.Context, client *http.Client, mirrors []string, source string) []MirrorProbeResult {
	// Mirrors are probed a few at a time: one after another, a list of slow
	// or dead mirrors took a full timeout each. Results keep the list order.
	results := make([]MirrorProbeResult, len(mirrors))
	limit := make(chan struct{}, gostMirrorProbeParallel)
	var wg sync.WaitGroup
	for i, mirror := range mirrors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				results[i] = MirrorProbeResult{Mirror: mirror, Reason: "timeout"}
				return
			}
			results[i] = probeGostMirror(ctx, client, mirror, source)
		}()
	}
	wg.Wait()
	client.CloseIdleConnections()
	return results
}

// gostMirrorProbeParallel bounds concurrent mirror probes per job.
const gostMirrorProbeParallel = 4

// probeGostMirror requests the first kilobyte of the archive via one mirror.
func probeGostMirror(ctx context.Context, client *http.Client, mirror, source string) MirrorProbeResult {
	started := time.Now()
	item := MirrorProbeResult{Mirror: mirror}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mirror+source, nil)
	if err == nil {
		req.Header.Set("Range", "bytes=0-1023")
		var resp *http.Response
		resp, err = client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			item.Status = resp.StatusCode
			switch {
			case resp.StatusCode != 200 && resp.StatusCode != 206:
				item.Reason = "http"
			case strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html"):
				item.Reason = "html"
			default:
				item.OK = true
			}
		}
	}
	if err != nil {
		item.Reason = "err"
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			item.Reason = "timeout"
		}
	}
	item.Ms = time.Since(started).Milliseconds()
	return item
}
