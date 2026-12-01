package control

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Version                                                               string
	DataDir, DatabaseURL, PublicURL, MasterKey, AdminEmail, AdminPassword string
	NodeScript, ReinstallScript, ReinstallSHA256                          string
	SecureCookies                                                         bool
	TrustedProxyCIDRs                                                     []string
}

type App struct {
	Store            *Store
	Config           Config
	aead             cipher.AEAD
	rateMu           sync.Mutex
	rates            map[string][]int64
	mailSender       func(context.Context, SMTPConfig, string, string, EmailMessage) error
	trustedProxies   []*net.IPNet
	passwordRecovery *passwordRecovery
	relayDiagnostics relayDiagnosticBroker
	relayWorkMu      sync.Mutex
	relayWorkWG      sync.WaitGroup
	relayWorkCtx     context.Context
	relayWorkCancel  context.CancelFunc
	relayWorkClosed  bool
	relayVerify      relayVerifyWork
	relayProbe       relayProbeMonitor
	public           publicCache
	credentials      credentialCache
	auth             authCache
	capacity         capacityCache
}

func New(c Config) (*App, error) {
	if c.Version == "" {
		c.Version = "dev"
	}
	var trusted []*net.IPNet
	for _, cidr := range c.TrustedProxyCIDRs {
		if strings.TrimSpace(cidr) == "" {
			continue
		}
		_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", cidr, err)
		}
		trusted = append(trusted, network)
	}
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if c.PublicURL != "" {
		u, err := url.Parse(c.PublicURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("PublicURL must be an http(s) origin")
		}
		c.PublicURL = strings.TrimRight(c.PublicURL, "/")
		if u.Scheme == "https" {
			c.SecureCookies = true
		}
	}
	key, err := masterKey(c)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	store, err := openStore(c)
	if err != nil {
		return nil, err
	}
	a := &App{Store: store, Config: c, aead: aead, rates: map[string][]int64{}, trustedProxies: trusted}
	a.relayWorkCtx, a.relayWorkCancel = context.WithCancel(context.Background())
	a.mailSender = sendSMTP
	if err = a.initialize(); err != nil {
		store.Close()
		return nil, err
	}
	a.passwordRecovery = newPasswordRecovery()
	return a, nil
}

func masterKey(c Config) ([]byte, error) {
	if c.MasterKey != "" {
		for _, decode := range []func(string) ([]byte, error){hex.DecodeString, base64.StdEncoding.DecodeString, base64.RawURLEncoding.DecodeString} {
			if key, err := decode(c.MasterKey); err == nil && len(key) == 32 {
				return key, nil
			}
		}
		return nil, errors.New("MASTER_KEY must encode exactly 32 random bytes as hex or base64")
	}
	if err := os.MkdirAll(c.DataDir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(c.DataDir, "master.key")
	if key, err := os.ReadFile(path); err == nil {
		if len(key) != 32 {
			return nil, errors.New("invalid data/master.key; preserve the existing key to decrypt stored credentials")
		}
		return key, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		return masterKey(c)
	}
	if err != nil {
		return nil, err
	}
	_, writeErr := f.Write(key)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return key, nil
}

func (a *App) Close() error {
	a.relayWorkMu.Lock()
	a.relayWorkClosed = true
	if a.relayWorkCancel != nil {
		a.relayWorkCancel()
	}
	a.relayWorkMu.Unlock()
	a.relayWorkWG.Wait()
	relayFrontProvisioners.Delete(a)
	if a.passwordRecovery != nil {
		a.passwordRecovery.close()
	}
	return a.Store.Close()
}

func ID() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("cryptographic random source unavailable: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func (a *App) Seal(plain []byte) (string, error) {
	nonce := make([]byte, a.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(a.aead.Seal(nonce, nonce, plain, []byte("msboost:v1"))), nil
}

func (a *App) Open(sealed string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(b) < a.aead.NonceSize() {
		return nil, errors.New("invalid encrypted secret")
	}
	return a.aead.Open(nil, b[:a.aead.NonceSize()], b[a.aead.NonceSize():], []byte("msboost:v1"))
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func Fail(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]any{"error": msg})
}

func Decode(r *http.Request, v any) error {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return errors.New("请求必须使用 application/json")
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return errors.New("请求 JSON 格式或字段无效")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("请求只能包含一个 JSON 对象")
	}
	return nil
}

type authContextKey struct{}
type requestIdentity struct {
	user    *User
	session *Session
	hash    string
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *App) identity(r *http.Request) (*requestIdentity, error) {
	if found, ok := r.Context().Value(authContextKey{}).(*requestIdentity); ok && found != nil {
		return found, nil
	}
	cookie, err := r.Cookie("msboost_session")
	if err != nil || len(cookie.Value) < 32 || len(cookie.Value) > 200 {
		return nil, errors.New("请先登录")
	}
	index, err := a.authSnapshot()
	if err != nil {
		return nil, err
	}
	return index.identityFrom(tokenHash(cookie.Value))
}

func (a *App) User(r *http.Request) (*User, error) {
	i, err := a.identity(r)
	if err != nil {
		return nil, err
	}
	return i.user, nil
}
func (a *App) Admin(r *http.Request) (*User, error) {
	u, err := a.User(r)
	if err != nil {
		return nil, err
	}
	if u.Role != "admin" {
		return nil, errors.New("仅管理员可执行此操作")
	}
	return u, nil
}

// Authenticate is applied once around the complete API router. It validates
// browser origins and requires a session-bound token for authenticated writes.
func (a *App) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		api := strings.HasPrefix(r.URL.Path, "/api/")
		// Anonymous public reads are answered from an in-memory snapshot and use
		// no identity, so they skip both whole-state reads below.
		publicRead := (r.Method == "GET" || r.Method == "HEAD") && strings.HasPrefix(r.URL.Path, "/api/public/")
		// Cover GET-based payment callbacks and executor polling as well as
		// ordinary writes. Store.Update remains the authoritative race barrier
		// for requests and workers already in flight when the gate was acquired.
		var index *authIndex
		if api && !publicRead {
			// One revision read per request; the gate, sessions and users are
			// decoded only after the database changed.
			var gateErr error
			index, gateErr = a.authSnapshot()
			if gateErr == nil && index.gate {
				gateErr = ErrBackupPauseActive
			}
			if gateErr != nil {
				w.Header().Set("Retry-After", "30")
				Fail(w, http.StatusServiceUnavailable, "控制面暂不可用或正在进行整站备份，请稍后重试；此响应不代表节点中转已停止")
				return
			}
		}
		// Gateway callbacks are server-to-server and authenticated only by
		// their signature: no session, origin or CSRF token decides a payment,
		// even when a browser cookie happens to be attached.
		if api && paymentNotifyPath(r) {
			next.ServeHTTP(w, r)
			return
		}
		unsafe := r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS"
		if unsafe {
			origin := r.Header.Get("Origin")
			expected := a.Config.PublicURL
			if expected == "" {
				scheme := "http"
				if r.TLS != nil {
					scheme = "https"
				}
				expected = scheme + "://" + r.Host
			}
			if (origin != "" && origin != expected) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				Fail(w, http.StatusForbidden, "请求来源校验失败")
				return
			}
		}
		// Static files and pages need no session; only API handlers read it.
		if !api || publicRead {
			next.ServeHTTP(w, r)
			return
		}
		var identity *requestIdentity
		var err error
		if cookie, cookieErr := r.Cookie("msboost_session"); cookieErr == nil && len(cookie.Value) >= 32 && len(cookie.Value) <= 200 {
			identity, err = index.identityFrom(tokenHash(cookie.Value))
		} else {
			err = errors.New("请先登录")
		}
		if err == nil {
			if unsafe && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(identity.session.CSRFToken)) != 1 {
				Fail(w, http.StatusForbidden, "CSRF 校验失败，请刷新页面")
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), authContextKey{}, identity))
		}
		next.ServeHTTP(w, r)
	})
}

// paymentNotifyPath matches exactly the registered
// GET/POST /api/payments/epay/{channel}/notify routes.
func paymentNotifyPath(r *http.Request) bool {
	if r.Method != "GET" && r.Method != "POST" {
		return false
	}
	channel, ok := strings.CutPrefix(r.URL.Path, "/api/payments/epay/")
	if !ok {
		return false
	}
	channel, ok = strings.CutSuffix(channel, "/notify")
	return ok && channel != "" && !strings.Contains(channel, "/")
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// Only proxy hops in an explicit allowlist may supply forwarding information.
// Walk from the server toward the client; stop at the first untrusted hop.
func (a *App) clientIP(r *http.Request) string {
	peer := remoteIP(r)
	trusted := func(raw string) bool {
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil {
			return false
		}
		for _, network := range a.trustedProxies {
			if network.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !trusted(peer) {
		return peer
	}
	// Several X-Forwarded-For header lines form one list (RFC 9110). Reading
	// only the first line let a client's own header hide the hops a trusted
	// proxy appended on a later line, and so pick its own rate-limit bucket.
	forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(forwarded) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(forwarded[i])
		ip := net.ParseIP(hop)
		if ip == nil {
			return peer
		}
		peer = ip.String()
		if !trusted(peer) {
			return peer
		}
	}
	return peer
}

// IPv6 clients usually control at least a /64, so per-address limits group
// the whole prefix instead of granting one bucket per address.
func (a *App) rateIP(r *http.Request) string {
	raw := a.clientIP(r)
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() != nil {
		return raw
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

const (
	rateCompactKeys = 10000
	rateMaxKeys     = 20000
)

// Rate limits do not trust X-Forwarded-For; configure the reverse proxy to
// preserve a safe source address instead of accepting a client-supplied IP.
func (a *App) allow(key string, maximum int, window time.Duration) bool {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	if !a.rateAvailableLocked(key, maximum, window) {
		return false
	}
	a.rateRecordLocked(key)
	return true
}

// allowBoth consumes one event from each bucket only when both have room.
func (a *App) allowBoth(first string, firstMax int, second string, secondMax int, window time.Duration) bool {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	if !a.rateAvailableLocked(first, firstMax, window) || !a.rateAvailableLocked(second, secondMax, window) {
		return false
	}
	a.rateRecordLocked(first)
	a.rateRecordLocked(second)
	return true
}

// limited checks a bucket without consuming it and record adds one event.
// Login uses the pair so only failed passwords count against an account.
func (a *App) limited(key string, maximum int, window time.Duration) bool {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	return !a.rateAvailableLocked(key, maximum, window)
}

func (a *App) record(key string) {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	a.rateRecordLocked(key)
}

// refund removes a bucket's most recent event, for an action that was
// counted and then not carried out (such as a mail queue that was full).
func (a *App) refund(key string) {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	switch events := a.rates[key]; len(events) {
	case 0:
	case 1:
		delete(a.rates, key)
	default:
		a.rates[key] = events[:len(events)-1]
	}
}

func (a *App) forget(key string) {
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	delete(a.rates, key)
}

func (a *App) rateAvailableLocked(key string, maximum int, window time.Duration) bool {
	cutoff := time.Now().Add(-window).UnixMilli()
	valid := a.rates[key][:0]
	for _, at := range a.rates[key] {
		if at > cutoff {
			valid = append(valid, at)
		}
	}
	if len(valid) == 0 {
		delete(a.rates, key)
	} else {
		a.rates[key] = valid
	}
	return len(valid) < maximum
}

func (a *App) rateRecordLocked(key string) {
	now := time.Now().UnixMilli()
	if _, exists := a.rates[key]; !exists && len(a.rates) >= rateCompactKeys {
		a.compactRatesLocked(now)
	}
	a.rates[key] = append(a.rates[key], now)
}

// A full table never refuses everyone: idle buckets go first, then the least
// recently active ones, so a flood of attacker-chosen keys cannot lock out
// unrelated logins.
func (a *App) compactRatesLocked(now int64) {
	for k, events := range a.rates {
		if len(events) == 0 || events[len(events)-1] <= now-int64(time.Hour/time.Millisecond) {
			delete(a.rates, k)
		}
	}
	if len(a.rates) < rateMaxKeys {
		return
	}
	type bucket struct {
		key  string
		last int64
	}
	buckets := make([]bucket, 0, len(a.rates))
	for k, events := range a.rates {
		buckets = append(buckets, bucket{key: k, last: events[len(events)-1]})
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].last < buckets[j].last })
	for _, b := range buckets[:len(buckets)-rateMaxKeys*3/4] {
		delete(a.rates, b.key)
	}
}

func boolSetting(s *State, key string) bool { v, _ := s.Settings[key].(bool); return v }
