package executor

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type Engine struct {
	Remote   Remote
	TCPProbe func(context.Context, string, int) string
	// UDPProbe checks a node configuration's UDP binding from outside; nil
	// uses the Verifier's mihomo tunnel (see Verifier.ProbeUDP).
	UDPProbe func(context.Context, []byte) string
	// Verifier checks relay targets; nil uses mihomo (see verify.go).
	Verifier *Verifier
	// GOST archives are administrator-pinned; unsupported architectures fail closed.
	GostAMD64URL    string
	GostAMD64SHA256 string
	GostARM64URL    string
	GostARM64SHA256 string
	// Digests of the extracted binaries; empty keeps the download-then-check
	// flow for that architecture.
	GostAMD64BinSHA256 string
	GostARM64BinSHA256 string
	// GostCache enables the SSH push fallback; nil (for example the local
	// edition) never pushes.
	GostCache *GostCache
}

func NewEngine() *Engine { return &Engine{Remote: SSHRemote{}} }

// ProgressFunc receives a step boundary of one job. It is passed per job
// through the context, never stored on the shared Engine, so parallel slots
// cannot overwrite each other's callback.
type ProgressFunc func(phase string)

type progressKey struct{}

// WithProgress attaches a job's progress callback to its context.
func WithProgress(ctx context.Context, fn ProgressFunc) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// reportPhase is best effort and never blocks or changes the job.
func reportPhase(ctx context.Context, phase string) {
	if fn, ok := ctx.Value(progressKey{}).(ProgressFunc); ok && fn != nil {
		fn(phase)
	}
}
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func encodedAssignment(name, value string) string {
	return name + "=$(printf '%s' '" + base64.StdEncoding.EncodeToString([]byte(value)) + "' | base64 -d)\n"
}
func verifyAsset(a Asset) error {
	sum := sha256.Sum256(a.Data)
	if len(a.Data) == 0 || a.SHA256 != hex.EncodeToString(sum[:]) {
		return errors.New("安装脚本完整性校验失败")
	}
	return nil
}
func prepareAsset(a Asset) string {
	return "set -Eeuo pipefail\numask 077\n" + diagnosticPrelude + "[ \"$(id -u)\" = 0 ]\nwork=$(mktemp -d /run/msboost-task.XXXXXX)\ntrap 'rm -rf -- \"$work\"' EXIT\nprintf '%s' '" + base64.StdEncoding.EncodeToString(a.Data) + "' | base64 -d > \"$work/installer.sh\"\nprintf '%s  %s\\n' '" + a.SHA256 + "' \"$work/installer.sh\" | sha256sum -c - >/dev/null\n"
}

// Debian eligibility is checked on every customer VPS before BBR, package
// installation, or any other managed-state mutation. A rejected host receives
// only this read-only SSH command.
const debianPreflightScript = `set -Eeuo pipefail
export LC_ALL=C
if [ ! -r /etc/os-release ]; then
  printf 'MSBOOST_ERROR_CODE=unsupported_debian\nMSBOOST_ERROR_PHASE=preflight\n'
  exit 1
fi
. /etc/os-release
if [ "${ID:-}" != debian ] || [[ ! "${VERSION_ID:-}" =~ ^[0-9]+$ ]] || (( 10#${VERSION_ID:-0} < 11 )); then
  printf 'MSBOOST_ERROR_CODE=unsupported_debian\nMSBOOST_ERROR_PHASE=preflight\n'
  exit 1
fi
[ "$(id -u)" = 0 ]
[ -d /run/systemd/system ]
command -v systemctl >/dev/null
printf 'MSBOOST_READY=1\n'
`

func (e *Engine) preflightDebian(ctx context.Context, host SSH, r Result) (Result, bool) {
	out, err := e.Remote.Run(ctx, host, debianPreflightScript)
	if err != nil {
		return failRemote(r, "preflight", out, err), false
	}
	if marker(out, "MSBOOST_READY") != "1" {
		return failRemote(r, "preflight", out, diagnosticError("execution_failed")), false
	}
	return r, true
}
func marker(out []byte, key string) string {
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, key+"=") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+"="))
		}
	}
	return ""
}
func failed(r Result, phase, message string) Result {
	code := "execution_failed"
	switch phase {
	case "validate":
		code = "invalid_request"
	case "integrity":
		code = "integrity_failed"
	case "config":
		code = "invalid_config"
	}
	return failRemote(r, phase, nil, PublicDiagnostic(code, phase))
}

// Execute may run concurrently in several slots. It never writes the shared
// Engine: defaults are filled in on a per-job copy.
func (e *Engine) Execute(ctx context.Context, job Job) Result {
	local := *e
	if local.Remote == nil {
		local.Remote = SSHRemote{}
	}
	if local.TCPProbe == nil {
		local.TCPProbe = probeTCP
	}
	if local.Verifier == nil {
		local.Verifier = &Verifier{}
	}
	if local.UDPProbe == nil {
		local.UDPProbe = local.Verifier.ProbeUDP
	}
	return local.execute(ctx, job)
}

func (e *Engine) execute(ctx context.Context, job Job) Result {
	r := Result{ID: job.ID, Lease: job.Lease}
	if job.Request.Kind == "gost-mirror-probe" {
		return e.probeGostMirrors(ctx, job, r)
	}
	if job.Request.Kind == "fingerprint" {
		fp, alg, err := e.Remote.Probe(ctx, job.Request.SSH.Host, job.Request.SSH.Port)
		if err != nil {
			return failRemote(r, "fingerprint", nil, err)
		}
		r.State = "succeeded"
		r.Fingerprint = fp
		r.Algorithm = alg
		return r
	}
	if job.Request.Kind == "front" {
		return e.front(ctx, job, r)
	}
	if err := ValidateRequest(job.Request); err != nil {
		return failed(r, "validate", err.Error())
	}
	switch job.Request.Kind {
	case "deploy":
		return e.deploy(ctx, job, r)
	case "upgrade":
		return e.upgrade(ctx, job, r)
	case "fetch-config":
		return e.fetchConfig(ctx, job, r)
	case "dd":
		return e.dd(ctx, job, r)
	case "relay", "relay-code":
		return e.relay(ctx, job, r)
	case "relay-check":
		return e.relayCheck(ctx, job, r)
	case "relay-inventory":
		return e.relayInventory(ctx, job, r)
	case "relay-manage":
		return e.relayManage(ctx, job, r)
	case "relay-verify":
		return e.relayVerify(ctx, job, r)
	case "cleanup", "cleanup-preview":
		return e.cleanup(ctx, job, r)
	}
	return failed(r, "validate", "不支持的任务")
}
func (e *Engine) deploy(ctx context.Context, job Job, r Result) Result {
	if err := verifyAsset(job.Script); err != nil {
		return failed(r, "integrity", err.Error())
	}
	reportPhase(ctx, "preflight")
	if checked, ok := e.preflightDebian(ctx, job.Request.SSH, r); !ok {
		return checked
	}
	reportPhase(ctx, "install")
	script := prepareAsset(job.Script) + bbrTuneScript + encodedAssignment("MSBOOST_SERVER_IP", job.Request.SSH.Host) + "export MSBOOST_SERVER_IP\nmsboost_phase=install\n"
	script += encodedAssignment("node_user", "msboost-"+randomHex(8)) + encodedAssignment("node_pass", randomHex(24))
	// Fresh mode replaces the prior managed authentication and port. The
	// installer still snapshots managed files so a failed replacement can roll
	// back without deleting an existing working node.
	// MSBOOST_UDP=1: this executor reads configurations with a UDP binding,
	// so the node serves UDP too; without it the installer stays TCP-only.
	script += "MSBOOST_FORCE_FRESH=1 MSBOOST_UDP=1 bash \"$work/installer.sh\" \"$node_user\" \"$node_pass\" >\"$work/private.log\" 2>&1\n"
	// SSH protection comes last: the node is already running, and the step
	// reports its own status without affecting the deploy.
	script += nodeConfigTail + fail2banStep(job.Request.Fail2ban)
	out, err := e.Remote.Run(ctx, job.Request.SSH, script)
	r.Health = &Health{BBR: marker(out, "MSBOOST_BBR")}
	if err != nil {
		return failRemote(r, "install", out, err)
	}
	data, err := base64.StdEncoding.DecodeString(marker(out, "MSBOOST_CONFIG"))
	if err != nil || len(data) == 0 {
		return failed(r, "config", "未取得经过验证的客户端配置")
	}
	info, err := ParseClientConfig(data)
	if err != nil {
		return failed(r, "config", "安装结果的客户端配置格式不符合要求")
	}
	if info.TargetHost != job.Request.SSH.Host {
		return failed(r, "config", "安装结果入口与已确认的服务器不一致")
	}
	reportPhase(ctx, "self_test")
	r.State = "succeeded"
	r.Phase = "complete"
	r.Message = "节点服务及全程 TCP 测速协议自测通过；公网 TCP 和 UDP 单独检查，游戏连通性尚未验证"
	r.Config = data
	r.Health = &Health{Service: "running", LocalSelfTest: "passed", PublicTCP: e.TCPProbe(ctx, info.TargetHost, info.TargetPort), PublicUDP: e.UDPProbe(ctx, data), Game: "not_tested", BBR: marker(out, "MSBOOST_BBR")}
	if job.Request.Fail2ban != nil {
		r.Health.Fail2ban = fail2banStatus(out)
	}
	return r
}
func probeTCP(ctx context.Context, host string, port int) string {
	conn, err := (&net.Dialer{Timeout: 7 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return "unreachable"
	}
	_ = conn.Close()
	return "reachable"
}
func (e *Engine) dd(ctx context.Context, job Job, r Result) Result {
	if err := verifyAsset(job.Script); err != nil {
		return failed(r, "integrity", err.Error())
	}
	opts := job.Request.DD
	p := job.Request.SSH.Password
	port := job.Request.SSH.Port
	if opts.PasswordMode == "new" {
		p = opts.NewPassword
	}
	if opts.PortMode == "new" {
		port = opts.NewPort
	}
	script := prepareAsset(job.Script) + encodedAssignment("new_port", strconv.Itoa(port))
	login := `--password "$new_password"`
	if job.Request.SSH.UsesKey() && opts.LoginMode == "key" {
		// The script cannot set a password and a key together. Only the public
		// half derived from the private key is written into the new system.
		key, err := AuthorizedKey(job.Request.SSH)
		if err != nil {
			return failed(r, "validate", err.Error())
		}
		script += encodedAssignment("new_ssh_key", key)
		login = `--ssh-key "$new_ssh_key"`
	} else {
		script += encodedAssignment("new_password", p)
	}
	// The pinned upstream prompts for a username even when password is supplied.
	// Supply it explicitly and detach stdin so an unexpected prompt cannot read
	// the remaining outer bash script (including the preparation success marker).
	script += "msboost_phase=prepare\nbash \"$work/installer.sh\" debian 12 --username root " + login + " --ssh-port \"$new_port\" </dev/null >\"$work/private.log\" 2>&1\nprintf 'MSBOOST_PREPARED=1\\n'\n"
	reportPhase(ctx, "prepare")
	out, err := e.Remote.Run(ctx, job.Request.SSH, script)
	if err != nil || marker(out, "MSBOOST_PREPARED") != "1" {
		return failRemote(r, "prepare", out, err)
	}
	reportPhase(ctx, "reboot")
	commitCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err = e.Remote.Run(commitCtx, job.Request.SSH, "set -e\n[ \"$(id -u)\" = 0 ]\nsystemctl reboot\nprintf 'MSBOOST_REBOOT_SUBMITTED=1\\n'\nsleep 120\n")
	var missing *ssh.ExitMissingError
	disconnected := errors.As(err, &missing) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
	if marker(out, "MSBOOST_REBOOT_SUBMITTED") == "1" && disconnected {
		r.State = "executed"
		r.Phase = "submitted"
		r.Message = "已执行 DD 操作，请等待15分钟以上，再执行部署 MSBOOST。此状态仅表示操作已提交，不表示系统安装完成。"
		return r
	}
	r.State = "unknown"
	r.Phase = "submission_unknown"
	r.Message = "提交结果不明确：准备已成功，但未同时确认重启提交与预期断线。请从 VPS 控制台核实，禁止自动重试。"
	return r
}
func resolvePublicTarget(ctx context.Context, host string) (string, error) {
	return resolvePublicTargetLike(ctx, host, "")
}

// lookupNetIP resolves names for resolvePublicTargetLike; tests replace it.
var lookupNetIP = net.DefaultResolver.LookupNetIP

// resolvePublicTargetLike is resolvePublicTarget preferring an address in the
// family of like, an IP. A paid-route entry admits a front only from its
// registered address, so a front must reach it in that address's family.
func resolvePublicTargetLike(ctx context.Context, host, like string) (string, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if err := PublicIP(ip.String()); err != nil {
			return "", err
		}
		return ip.String(), nil
	}
	ips, err := lookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return "", errors.New("目标域名解析失败")
	}
	for _, ip := range ips {
		if err := PublicIP(ip.String()); err != nil {
			return "", errors.New("目标域名包含内部或保留地址")
		}
	}
	// Freeze resolution into runtime config to prevent later DNS rebinding.
	if want, err := netip.ParseAddr(like); err == nil {
		for _, ip := range ips {
			if ip.Unmap().Is4() == want.Unmap().Is4() {
				return ip.Unmap().String(), nil
			}
		}
	}
	return ips[0].String(), nil
}

func (e *Engine) relay(ctx context.Context, job Job, r Result) Result {
	out := e.deployRelay(ctx, job, r)
	if out.State != "succeeded" {
		// The panel refuses a failed result that still carries an entry
		// ("失败任务不能交付配置"); a rejected upload would hold both servers
		// until the job deadline. An unfinished relay never hands one out.
		out.Config, out.Hops = nil, nil
	}
	return out
}

func (e *Engine) deployRelay(ctx context.Context, job Job, r Result) Result {
	// Only the new relay-code kind reports which server failed; older panels
	// never issue it, so their strict result decoding never sees the field.
	role := func(out Result, name string) Result {
		if job.Request.Kind == "relay-code" {
			out.FailedRole = name
		}
		return out
	}
	info, err := ParseClientConfig(job.Request.ClientConfig)
	if err != nil {
		return failed(r, "config", err.Error())
	}
	// A dual-stack target name resolves to the relay server's own address
	// family: an IPv4-only relay must not be handed the target's IPv6.
	target, err := resolvePublicTargetLike(ctx, info.TargetHost, job.Request.SSH.Host)
	if err != nil {
		return failed(r, "target", err.Error())
	}
	// Validate both SSH endpoints before any mutation, including their confirmed host keys.
	reportPhase(ctx, "preflight")
	for i, s := range []*SSH{&job.Request.SSH, job.Request.Front} {
		if s == nil {
			continue
		}
		if checked, ok := e.preflightDebian(ctx, *s, r); !ok {
			return role(checked, map[int]string{0: "relay", 1: "front"}[i])
		}
	}
	rate := job.Request.RateMbps
	if rate == 0 {
		rate = DefaultRelayRateMbps
	}
	reportPhase(ctx, "install")
	port, udp, bbr, gost, err := e.installRelay(ctx, job, job.Request.SSH, target, info.TargetPort, job.ID+"r", RelayRateBytes(rate), job.Request.Meta, rate, RelayUDP(info.UDP, info.TargetPort))
	r.Health = &Health{BBR: bbr}
	r.GostDownload = gost
	if err != nil {
		return role(failRemote(r, "relay", nil, err), "relay")
	}
	r.Hops = []Hop{{FromHost: job.Request.SSH.Host, FromPort: port, ToHost: info.TargetHost, ToPort: info.TargetPort, UDP: udp}}
	entryHost, entryPort := job.Request.SSH.Host, port
	relayUDP := udp
	publicUDP := ""
	if opts := job.Request.Verify; opts != nil {
		reportPhase(ctx, "verify")
		// The check proves where the relay leads, so it goes to the relay
		// server itself: a customer front, often a domestic server with an
		// allowlist or behind a congested border, would fail a working target.
		// The relay port admits any source; the user's configuration still
		// leads to the front. UDP is checked as far as the relay serves it.
		// It runs before the customer's front is touched, so a refused target
		// changes nothing on the user's own server.
		checked, err := RewriteClientConfig(job.Request.ClientConfig, job.Request.SSH.Host, port)
		if err == nil && relayUDP {
			checked, err = WithUDPBinding(checked)
		}
		if err != nil {
			return failed(r, "config", "入口配置生成失败")
		}
		report := e.verifier().Verify(ctx, checked, *opts)
		if job.Request.Front == nil {
			// Through a front the delivered entry is the front; UDP there is
			// probed below on its own.
			publicUDP = report.UDP
		}
		r.Verify = &report
		if opts.Mode == "enforce" && (VerifyBlocks(report.Code) || report.Code == VerifyEntryUnreachable) {
			// Nothing of a refused relay is left behind, and no entry leaves.
			r.Config, r.Hops = nil, nil
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if err := e.cleanupRelay(cleanupCtx, job.Request.SSH, job.ID+"r"); err != nil {
				return role(failRemote(r, "cleanup", nil, diagnosticError("cleanup_failed")), "relay")
			}
			code := map[string]string{VerifyTunnelFailed: "verify_tunnel_failed", VerifyNotMSBOOST: "verify_not_msboost", VerifyEntryUnreachable: "verify_entry_unreachable"}[report.Code]
			return role(failRemote(r, "verify", nil, diagnosticError(code)), "target")
		}
		if job.Request.Meta != nil {
			// Best effort: the owner's server notes the check for its manager.
			e.recordVerified(ctx, job.Request.SSH, job.ID+"r", report.Code)
		}
	}
	if job.Request.Front != nil {
		// The front belongs to the user. A relay code's private owner note is
		// recorded only on the owner's server; the front keeps the user's remark.
		var frontMeta *RelayMeta
		if job.Request.Meta != nil {
			copied := *job.Request.Meta
			copied.Remark = job.Request.Remark
			frontMeta = &copied
		}
		frontPort, frontUDP, frontBBR, _, err := e.installRelay(ctx, job, *job.Request.Front, job.Request.SSH.Host, port, job.ID+"f", RelayRateBytes(rate), frontMeta, rate, udp)
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if cleanupErr := e.cleanupRelay(cleanupCtx, job.Request.SSH, job.ID+"r"); cleanupErr != nil {
				return role(failRemote(r, "cleanup", nil, diagnosticError("cleanup_failed")), "relay")
			}
			return role(failRemote(r, "front", nil, err), "front")
		}
		if frontBBR != bbr {
			bbr = "partial"
		}
		r.Hops = append(r.Hops, Hop{FromHost: job.Request.Front.Host, FromPort: frontPort, ToHost: job.Request.SSH.Host, ToPort: port, UDP: frontUDP})
		entryHost = job.Request.Front.Host
		entryPort = frontPort
		udp = udp && frontUDP
	}
	r.Config, err = RewriteClientConfig(job.Request.ClientConfig, entryHost, entryPort)
	if err == nil && udp {
		r.Config, err = WithUDPBinding(r.Config)
	}
	if err != nil {
		return failed(r, "config", "入口配置生成失败")
	}
	if job.Request.Remark != "" {
		var doc map[string]any
		if json.Unmarshal(r.Config, &doc) == nil {
			profile := doc["profiles"].([]any)[0].(map[string]any)
			profile["profileName"] = job.Request.Remark
			doc["activeProfile"] = job.Request.Remark
			r.Config, _ = json.MarshalIndent(doc, "", "  ")
		}
	}
	r.State = "succeeded"
	r.Phase = "complete"
	served := "TCP"
	if udp {
		served = "TCP 和 UDP"
	}
	if publicUDP == "" {
		// The check above already tried UDP when it ran and passed.
		publicUDP = e.UDPProbe(ctx, r.Config)
	}
	r.Message = served + " 中转服务已真实绑定端口；每端口上下行各 " + strconv.Itoa(rate) + " Mbps，游戏连接尚未验证"
	r.Health = &Health{Service: "running", LocalSelfTest: "target_tcp_reachable", PublicTCP: e.TCPProbe(ctx, entryHost, entryPort), PublicUDP: publicUDP, Game: "not_tested", BBR: bbr}
	return r
}

// RelayUDP says whether a relay forwards UDP to a target: only when the
// node's configuration has UDP, and never to a port below 1024, where the
// services that answer spoofed datagrams with more data live.
func RelayUDP(configUDP bool, targetPort int) bool { return configUDP && targetPort >= 1024 }

func (e *Engine) verifier() *Verifier {
	if e.Verifier == nil {
		e.Verifier = &Verifier{}
	}
	return e.Verifier
}

// relayVerify checks a paid route's entry with the route configuration the
// panel supplied. The configuration exists only in this job's memory.
func (e *Engine) relayVerify(ctx context.Context, job Job, r Result) Result {
	report := e.verifier().Verify(ctx, job.Request.ClientConfig, *job.Request.Verify)
	r.Verify = &report
	r.State, r.Phase, r.Message = "succeeded", "complete", "已完成中转目标校验"
	return r
}

// recordVerified adds the result to the relay's meta.json for the server's
// manager. The values come from a fixed vocabulary and a clock.
func (e *Engine) recordVerified(ctx context.Context, s SSH, id, code string) {
	if !managedRelayID.MatchString(id) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	script := "set -Eeuo pipefail\numask 077\n" + encodedAssignment("task_id", id) + encodedAssignment("verify_code", code) + encodedAssignment("verify_at", time.Now().UTC().Format(time.RFC3339)) + relayVerifiedScript
	_, _ = e.Remote.Run(ctx, s, script)
}
func (e *Engine) front(ctx context.Context, job Job, r Result) Result {
	if err := ValidateSSH(job.Request.SSH); err != nil {
		return failed(r, "validate", err.Error())
	}
	target := job.Request.ForwardTarget
	if target == nil || target.Port < 1 || target.Port > 65535 {
		return failed(r, "validate", "内部前置任务目标无效")
	}
	// Current panels send an address in the front's family; an older one may
	// still send the entry's name.
	host, err := resolvePublicTargetLike(ctx, target.Host, job.Request.SSH.Host)
	if err != nil {
		return failed(r, "target", err.Error())
	}
	if checked, ok := e.preflightDebian(ctx, job.Request.SSH, r); !ok {
		return checked
	}
	port, udp, bbr, gost, err := e.installRelay(ctx, job, job.Request.SSH, host, target.Port, job.ID+"p", 0, nil, 0, RelayUDP(target.UDP, target.Port))
	r.Health = &Health{BBR: bbr}
	r.GostDownload = gost
	if err != nil {
		return failRemote(r, "front", nil, err)
	}
	r.State = "succeeded"
	r.Hops = []Hop{{FromHost: job.Request.SSH.Host, FromPort: port, ToHost: target.Host, ToPort: target.Port, UDP: udp}}
	r.Health = &Health{Service: "running", LocalSelfTest: "target_tcp_reachable", PublicTCP: e.TCPProbe(ctx, job.Request.SSH.Host, port), Game: "not_tested", BBR: bbr}
	return r
}
func validSHA(s string) bool { b, e := hex.DecodeString(s); return e == nil && len(b) == 32 }

// installRelay reports the bound port, whether it also forwards UDP, the BBR
// state and how GOST was obtained (only when the panel accepts the report).
func (e *Engine) runWithGost(ctx context.Context, job Job, s SSH, id, params, body string) ([]byte, *GostDownloadReport, error) {
	if len(id) > 100 || strings.ContainsAny(id, "/\\. \n\r'\"") {
		return nil, nil, errors.New("任务标识无效")
	}
	archOut, err := e.Remote.Run(ctx, s, "uname -m\n")
	if err != nil {
		return nil, nil, remoteDiagnostic(err, archOut, "preflight")
	}
	url, digest, binDigest := e.GostAMD64URL, e.GostAMD64SHA256, e.GostAMD64BinSHA256
	switch strings.TrimSpace(string(archOut)) {
	case "x86_64":
	case "aarch64", "arm64":
		url, digest, binDigest = e.GostARM64URL, e.GostARM64SHA256, e.GostARM64BinSHA256
	default:
		return nil, nil, diagnosticError("unsupported_system")
	}
	if !strings.HasPrefix(url, "https://github.com/go-gost/gost/releases/download/v") || !validSHA(digest) {
		return nil, nil, diagnosticError("executor_configuration")
	}
	if job.Request.Kind == "relay-manage" && !upgradePin(digest, binDigest) {
		return nil, nil, diagnosticError("executor_configuration")
	}
	if !validSHA(binDigest) {
		binDigest = ""
	}
	mirrors := gostMirrorsFor(job)
	_, streams := e.Remote.(StreamRemote)
	push := job.RelayPush && e.GostCache != nil && streams
	base := "set -Eeuo pipefail\numask 077\n" + diagnosticPrelude + encodedAssignment("gost_url", url) + encodedAssignment("gost_sha", digest) + encodedAssignment("gost_bin_sha", binDigest) + encodedAssignment("gost_mirrors", strings.Join(mirrors, "\n")) + encodedAssignment("task_id", id) + params
	flag := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	run := func(staged, skipDirect, allowFallback bool) ([]byte, error) {
		script := base + encodedAssignment("use_staged", flag(staged)) + encodedAssignment("skip_direct", flag(skipDirect)) + encodedAssignment("allow_fallback", flag(allowFallback)) + body
		return e.Remote.Run(ctx, s, script)
	}
	// Stage one: cache, then GitHub with a low-speed cut-off. Without a push
	// the same session continues with the acceleration prefixes.
	out, err := run(false, false, push)
	report := &GostDownloadReport{Attempts: parseGostAttempts(out, mirrors), DurationMs: gostDuration(out)}
	if marker(out, "MSBOOST_NEED_FALLBACK") == "1" {
		pushed := time.Now()
		outcome := e.pushGost(ctx, s, id, url, digest)
		report.Attempts = append(report.Attempts, GostAttempt{Source: "push", Result: outcome})
		report.DurationMs += time.Since(pushed).Milliseconds()
		if outcome == "ok" {
			out, err = run(true, true, false)
		} else {
			e.removeStagedGost(ctx, s, id)
			out, err = run(false, true, false)
		}
		report.Attempts = append(report.Attempts, parseGostAttempts(out, mirrors)...)
		report.DurationMs += gostDuration(out)
	}
	report.Source = parseGostSource(out, mirrors)
	if !job.GostReport || report.Source == "" && len(report.Attempts) == 0 {
		report = nil
	}
	return out, report, err
}

func (e *Engine) installRelay(ctx context.Context, job Job, s SSH, target string, targetPort int, id string, rateBytes int, meta *RelayMeta, rateMbps int, udp bool) (int, bool, string, *GostDownloadReport, error) {
	var record RelayMeta
	if meta != nil {
		record = *meta
	}
	udpFlag := "0"
	if udp {
		udpFlag = "1"
	}
	base := encodedAssignment("target_host", target) + encodedAssignment("target_port", strconv.Itoa(targetPort)) + encodedAssignment("rate_bytes", strconv.Itoa(rateBytes)) + encodedAssignment("udp", udpFlag)
	base += encodedAssignment("meta_source", record.Source) + encodedAssignment("meta_code_tail", record.CodeTail) + encodedAssignment("meta_user", record.User) + encodedAssignment("meta_panel", record.Panel) + encodedAssignment("meta_remark", record.Remark) + encodedAssignment("meta_rate", strconv.Itoa(rateMbps))
	out, report, err := e.runWithGost(ctx, job, s, id, base, relayInstallScript)
	if err != nil {
		return 0, false, marker(out, "MSBOOST_BBR"), report, remoteDiagnostic(err, out, "relay")
	}
	port, err := strconv.Atoi(marker(out, "MSBOOST_RELAY_PORT"))
	if err != nil || port < 20000 || port > 59999 {
		return 0, false, marker(out, "MSBOOST_BBR"), report, errors.New("未获得真实绑定的中转端口")
	}
	return port, udp && marker(out, "MSBOOST_RELAY_UDP") == "1", marker(out, "MSBOOST_BBR"), report, nil
}
func (e *Engine) cleanupRelay(ctx context.Context, s SSH, id string) error {
	if len(id) > 100 || strings.ContainsAny(id, "/\\. \n\r'\"") {
		return errors.New("invalid managed cleanup identity")
	}
	_, err := e.Remote.Run(ctx, s, "set -e\n"+encodedAssignment("task_id", id)+relayCleanupScript)
	return err
}
