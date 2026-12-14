package control

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

// RuleVerify is a paid-route rule's target verification. States:
//   - pending: a new rule not yet verified; with enforcement it cannot be
//     downloaded until it passes and is withdrawn if it keeps failing;
//   - unchecked: a rule from before verification, checked on the normal path;
//   - ok, failed, paused (enforced after the grace period) and exempt.
//
// Code is the last result, including ones that are never held against the
// user (target_down, entry_unreachable, unavailable).
type RuleVerify struct {
	State        string `json:"state"`
	Code         string `json:"code,omitempty"`
	Game         string `json:"game,omitempty"`
	Filter       string `json:"filter,omitempty"`
	CheckedAt    int64  `json:"checkedAt,omitempty"`
	PassedAt     int64  `json:"passedAt,omitempty"`
	FailedSince  int64  `json:"failedSince,omitempty"`
	Retries      int    `json:"retries,omitempty"`
	NextAt       int64  `json:"nextAt,omitempty"`
	PausedAt     int64  `json:"pausedAt,omitempty"`
	ExemptReason string `json:"exemptReason,omitempty"`
	// UDP is the last check of the rule's UDP through the relay (see
	// executor.ProbeUDP); empty while the rule has no UDP.
	UDP string `json:"udp,omitempty"`
	// Manual marks a check a user or administrator asked for: its task is
	// claimed as interactive work, not as a background recheck. Cleared once
	// that check has run.
	Manual bool `json:"manual,omitempty"`
	// Bind a successful result to what was actually checked. A new manual
	// request supersedes an in-flight one even within the same millisecond.
	PassedConfig      string `json:"passedConfig,omitempty"`
	RequestGeneration uint64 `json:"requestGeneration,omitempty"`
}

const (
	verifyCreateRetries = 2
	verifyCreateRetry   = time.Minute
	verifyQuickRetries  = 3
	verifyQuickRetry    = 10 * time.Minute
	verifyFailedEvery   = 6 * time.Hour
	verifyLaterEvery    = 30 * time.Minute
	verifyConcurrency   = 3
	verifyManualGap     = 2 * time.Minute
)

type routeVerifier func(context.Context, string, []byte, executor.VerifyOptions) (executor.VerifyReport, error)

var relayRouteVerifiers sync.Map

// SetRouteVerifier connects the task service that runs relay-verify jobs.
func (a *App) SetRouteVerifier(fn func(context.Context, string, []byte, executor.VerifyOptions) (executor.VerifyReport, error)) {
	relayRouteVerifiers.Store(a, routeVerifier(fn))
}

type verifyOutcome struct {
	at int64
	// regression: a rule that was passing, or not yet checked, now fails.
	regression bool
}

// relayVerifyWork is the scheduler's memory: checks in flight, each rule's
// latest outcome for the circuit breaker, and a wake-up for manual checks.
type relayVerifyWork struct {
	mu       sync.Mutex
	inFlight map[string]bool
	recent   map[string]verifyOutcome
	alerted  int64
	kick     chan struct{}
	// exitProbe, when set (tests), replaces the exit's TCP check of a target.
	exitProbe func(ctx context.Context, key, target string) string
}

func (w *relayVerifyWork) wake() {
	w.mu.Lock()
	if w.kick == nil {
		w.kick = make(chan struct{}, 1)
	}
	kick := w.kick
	w.mu.Unlock()
	select {
	case kick <- struct{}{}:
	default:
	}
}

func (w *relayVerifyWork) begin(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.inFlight == nil {
		w.inFlight = map[string]bool{}
	}
	if w.inFlight[key] || len(w.inFlight) >= verifyConcurrency {
		return false
	}
	w.inFlight[key] = true
	return true
}

func (w *relayVerifyWork) end(key string) {
	w.mu.Lock()
	delete(w.inFlight, key)
	w.mu.Unlock()
}

func (w *relayVerifyWork) busy(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.inFlight[key]
}

// breaker records one rule's outcome and reports whether so many rules that
// were passing fail at once that the checking side, not the users, is at
// fault. Only each rule's latest outcome in the last hour counts, so retries
// of one rule never add up; it takes at least three rules, and more than the
// given share of all rules checked in that hour.
func (w *relayVerifyWork) breaker(now int64, key string, blocking, regression bool, percent int) (tripped, alert bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.recent == nil {
		w.recent = map[string]verifyOutcome{}
	}
	for k, o := range w.recent {
		if o.at <= now-time.Hour.Milliseconds() {
			delete(w.recent, k)
		}
	}
	// A retry of a rule that just regressed is still that regression.
	prior := w.recent[key]
	w.recent[key] = verifyOutcome{at: now, regression: blocking && (regression || prior.regression)}
	regressed := 0
	for _, o := range w.recent {
		if o.regression {
			regressed++
		}
	}
	tripped = blocking && regressed >= 3 && regressed*100 > percent*len(w.recent)
	if tripped && w.alerted <= now-time.Hour.Milliseconds() {
		w.alerted, alert = now, true
	}
	return tripped, alert
}

func jitter(base time.Duration) int64 {
	spread := base.Milliseconds() / 10
	if spread <= 0 {
		return base.Milliseconds()
	}
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(2*spread+1))
	if err != nil {
		return base.Milliseconds()
	}
	return base.Milliseconds() - spread + n.Int64()
}

func randomWithin(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(d.Milliseconds()))
	if err != nil {
		return 0
	}
	return n.Int64()
}

// relayResumeRule restarts a paused rule the same way an administrator's
// resume does: a new version every segment has to acknowledge again.
func relayResumeRule(rule *UserRule) {
	if rule.State == "active" || rule.State == "pending" {
		return
	}
	rule.State = "pending"
	rule.Version++
	relayRuleEachLiveSegment(rule, time.Now().UnixMilli(), func(seg *RelaySegment) {
		seg.Runtime.Version = rule.Version
		seg.AckState, seg.AckAt = "pending", 0
	})
}

// relayVerifyMaintain adapts a rule to the current policy: a pause made by
// verification is lifted as soon as the policy no longer enforces, including
// when it is switched off, and rules from before verification get a first
// check spread over one interval.
func relayVerifyMaintain(s *State, rule *UserRule, v RelayVerifySettings, now int64) (changed bool, events []string) {
	var source *UserRule
	if rule.MigratedFromRuleID != "" {
		source = newRelayRuleIndex(s).byID[rule.MigratedFromRuleID]
	}
	return relayMaintainPair(s, rule, source, v, now)
}
func relayMaintainPair(s *State, rule, source *UserRule, v RelayVerifySettings, now int64) (changed bool, events []string) {
	live := v.Donation == "enforce" && relayCrossPair(source, rule) && source.State != "revoking" && (rule.State == "pending" || rule.State == "active")
	if rule.Verify != nil && rule.Verify.State == "paused" && v.Donation != "enforce" {
		rule.Verify.State, rule.Verify.PausedAt, rule.Verify.NextAt = "failed", 0, now
		if rule.State == "paused" {
			relayResumeRule(rule)
			relayRefreshPolicy(s, rule)
		}
		return true, []string{"relay.verify.resumed"}
	}
	// A pre-upgrade success or a changed path needs a fresh proof before
	// cutover. Never accelerate the retry schedule after a negative result.
	if c := rule.Verify; live && c != nil && c.State == "unchecked" && c.CheckedAt == 0 && c.Code == "" && c.Retries == 0 && c.NextAt > now {
		c.NextAt = now
		return true, nil
	}
	if c := rule.Verify; live && c != nil && c.State == "ok" &&
		c.Code == executor.VerifyOK && c.Retries == 0 && !c.Manual && c.NextAt > now &&
		!relayMigrationVerified(rule, v) {
		c.NextAt = now
		return true, nil
	}
	if v.Donation == "off" || rule.Verify != nil || rule.SealedConfig == "" || (rule.State != "active" && rule.State != "pending") {
		return false, nil
	}
	interval := time.Duration(v.RecheckHours) * time.Hour
	rule.Verify = &RuleVerify{State: "unchecked", NextAt: now}
	if !live {
		rule.Verify.NextAt += randomWithin(interval)
	}
	return true, nil
}

// Ignore leases and node observations. Only the active path is probed.
func relayVerifyConfig(rule *UserRule, settings RelayVerifySettings) string {
	parts := []any{rule.ID, rule.Version, rule.SealedConfig, rule.EntryAddress, rule.EntryPort,
		rule.TargetHash, rule.TargetHost, rule.TargetPort, rule.HasFront, rule.FrontHost,
		settings.GameTarget, settings.FilterBlocked, settings.FilterAllowed}
	// segments: active-only (the client configuration uses the current path)
	for _, seg := range rule.Segments {
		runtime := seg.Runtime
		runtime.LeaseUntil = 0
		parts = append(parts, seg.AgentID, seg.DeployID, runtime)
	}
	raw, _ := json.Marshal(parts)
	return commerceHash(string(raw))
}

func relayMigrationVerified(rule *UserRule, policy RelayVerifySettings) bool {
	check := rule.Verify
	return policy.Donation != "enforce" || check != nil && (check.State == "exempt" ||
		check.State == "ok" && check.Code == executor.VerifyOK && check.PassedAt > 0 &&
			check.PassedAt == check.CheckedAt && check.Retries == 0 && !check.Manual &&
			check.PassedConfig == relayVerifyConfig(rule, policy))
}

// relayVerifyDue says whether the scheduler should check a rule now. Paused
// rules are checked directly at the node, since their relay is stopped (see
// verifyRule, which does the same for rules with a customer front).
func relayVerifyDue(s *State, rule UserRule, v RelayVerifySettings, now int64) bool {
	check := rule.Verify
	if v.Donation == "off" || check == nil || check.State == "exempt" || check.NextAt > now || rule.SealedConfig == "" || relayRecoveryRequired(s, rule) {
		return false
	}
	user := s.Users[rule.UserID]
	route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
	if !ok || !route.Enabled || !relayEntitled(user, now) || !userCanUseRoute(user, route) {
		return false
	}
	if check.State == "paused" {
		return rule.State == "paused"
	}
	return rule.State == "active" && relayRuleView(s, rule, false, now).SyncState == "active"
}

// applyRuleVerify moves a rule's verification by one result and returns the
// audit events it caused. It also pauses, resumes or withdraws the rule.
func applyRuleVerify(s *State, rule *UserRule, report executor.VerifyReport, v RelayVerifySettings, now int64) []string {
	if rule.Verify == nil {
		rule.Verify = &RuleVerify{State: "unchecked"}
	}
	check := rule.Verify
	check.Code, check.CheckedAt, check.Game, check.Filter, check.UDP = report.Code, now, report.Game, report.Filter, report.UDP
	recheck := time.Duration(v.RecheckHours) * time.Hour
	grace := time.Duration(v.GraceHours) * time.Hour
	failing := executor.VerifyBlocks(report.Code) || (report.Code == executor.VerifyTargetDown && check.State == "pending")
	switch {
	case report.Code == executor.VerifyOK:
		resumed := check.State == "paused"
		check.State, check.PassedAt, check.FailedSince, check.Retries, check.PausedAt = "ok", now, 0, 0, 0
		check.PassedConfig = relayVerifyConfig(rule, v)
		check.NextAt = now + jitter(recheck)
		if resumed && rule.State == "paused" {
			relayResumeRule(rule)
			relayRefreshPolicy(s, rule)
			return []string{"relay.verify.resumed"}
		}
		return nil
	case !failing:
		// Not the user's fault: the node is down, the route or the executor
		// has a problem. Nothing counts; try again later.
		check.NextAt = now + verifyLaterEvery.Milliseconds()
		if report.Code == executor.VerifyEntryUnreachable {
			return []string{"relay.verify.route_problem"}
		}
		return nil
	}
	switch check.State {
	case "pending":
		if check.Retries < verifyCreateRetries {
			check.Retries++
			check.NextAt = now + verifyCreateRetry.Milliseconds()
			return nil
		}
		check.State, check.FailedSince, check.Retries = "failed", now, 0
		if v.Donation == "enforce" {
			check.NextAt = 0
			relayRevoke(rule, now, true)
			return []string{"relay.verify.refused"}
		}
		check.NextAt = now + verifyFailedEvery.Milliseconds()
		return []string{"relay.verify.failed"}
	case "ok", "unchecked":
		if check.FailedSince == 0 {
			check.FailedSince = now
		}
		if check.Retries < verifyQuickRetries {
			check.Retries++
			check.NextAt = now + verifyQuickRetry.Milliseconds()
			return nil
		}
		check.State, check.Retries = "failed", 0
		check.NextAt = now + verifyFailedEvery.Milliseconds()
		if v.Donation == "enforce" {
			check.NextAt = min(check.NextAt, check.FailedSince+grace.Milliseconds())
		}
		return []string{"relay.verify.failed"}
	case "failed":
		check.NextAt = now + verifyFailedEvery.Milliseconds()
		if v.Donation != "enforce" {
			return nil
		}
		if pauseAt := check.FailedSince + grace.Milliseconds(); now < pauseAt {
			check.NextAt = min(check.NextAt, pauseAt)
			return nil
		}
		check.State, check.PausedAt = "paused", now
		if rule.State == "active" || rule.State == "pending" {
			rule.State = "paused"
			relayRefreshPolicy(s, rule)
		}
		return []string{"relay.verify.paused"}
	default: // paused stays paused until a check passes
		check.NextAt = now + verifyFailedEvery.Milliseconds()
		return nil
	}
}

// relayVerifyLoop schedules rule checks every half minute, or at once when a
// user or administrator asks for one.
func (a *App) relayVerifyLoop(ctx context.Context) {
	a.relayVerify.wake()
	a.relayVerify.mu.Lock()
	kick := a.relayVerify.kick
	a.relayVerify.mu.Unlock()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-kick:
		}
		a.relayVerifyTick(ctx)
	}
}

func (a *App) relayVerifyTick(ctx context.Context) {
	value, ok := relayRouteVerifiers.Load(a)
	if !ok {
		return
	}
	verify := value.(routeVerifier)
	now := time.Now().UnixMilli()
	var due []string
	_ = a.Store.Update(func(s *State) error {
		settings := relayVerifySettings(s)
		idx := newRelayRuleIndex(s)
		for _, rule := range idx.rules {
			key := rule.UserID + ":" + rule.RouteID
			changed, events := relayMaintainPair(s, &rule, idx.byID[rule.MigratedFromRuleID], settings, now)
			if changed {
				if err := SaveDoc(s, "user_rules", key, rule); err != nil {
					return err
				}
				for _, event := range events {
					_ = commerceAudit(s, "system", event, rule.ID)
				}
			}
			if relayVerifyDue(s, rule, settings, now) {
				due = append(due, key)
			}
		}
		return relayVerifyPrune(s, now)
	})
	for _, key := range due {
		if !a.relayVerify.begin(key) {
			continue
		}
		go func(key string) {
			defer a.relayVerify.end(key)
			a.verifyRule(ctx, key, verify)
		}(key)
	}
}

// relayVerifyPrune drops relay-verify task records after a week; the rule
// keeps its own result, and the records hold no configuration.
func relayVerifyPrune(s *State, now int64) error {
	limit := now - 7*24*time.Hour.Milliseconds()
	for _, task := range ListDocs[Task](s, "tasks") {
		if task.Kind != "relay-verify" || task.UpdatedAt > limit || !relayTaskEnded(task.State) {
			continue
		}
		if o, ok := LoadDoc[taskOperation](s, "task_operations", task.ID); ok && o.Status != "resolved" {
			continue
		}
		DeleteDoc(s, "tasks", task.ID)
		DeleteDoc(s, "task_operations", task.ID)
	}
	return nil
}

type verifyNotice struct {
	userID, kind string
	at           int64
}

// verifyRule runs one check of a rule and applies its result.
//
// Through the route's real entry the node sees the route's exit as the
// source, the same as for real traffic, so it cannot treat a check apart. Two
// kinds of rule are checked at the node itself, with the same account: a
// paused rule, whose relay is stopped, and a rule with a customer front,
// whose entry admits only the front and whose front, being the customer's own
// server, already sees the executor anyway. A front far from the executor
// (a domestic server with an allowlist, a congested border) would otherwise
// fail checks of a working node.
//
// At the node, an unreachable "entry" is the node: the route's exit then
// tells a stopped node apart from one that took no connection from the
// executor. For the latter a front rule is checked through its front as
// before, so a direct check never does worse than the old way; a paused rule
// has no other way and gets no result this round. The executor's addresses
// are never published for customers to allow: a node that admits only the
// route's exit passes through its front, and anything else is a matter for
// an administrator (exemption).
func (a *App) verifyRule(ctx context.Context, key string, verify routeVerifier) {
	var rule UserRule
	var config, fallback []byte
	var options *executor.VerifyOptions
	var settings RelayVerifySettings
	target := ""
	direct := false
	err := a.Store.View(func(s *State) error {
		var ok bool
		rule, ok = LoadDoc[UserRule](s, "user_rules", key)
		settings = relayVerifySettings(s)
		if !ok || !relayVerifyDue(s, rule, settings, time.Now().UnixMilli()) {
			return errors.New("not due")
		}
		options = relayVerifyOptions(s, "log")
		raw, err := a.Open(rule.SealedConfig)
		if err != nil {
			return err
		}
		paused := rule.Verify.State == "paused"
		target = relayVerifyTarget(rule)
		if !paused && (!rule.HasFront || target == "") {
			config = raw
			return nil
		}
		if target == "" {
			clear(raw)
			return errors.New("missing validated public target")
		}
		host, portText, _ := net.SplitHostPort(target)
		port, _ := strconv.Atoi(portText)
		config, err = executor.RewriteClientConfig(raw, host, port)
		if err != nil || paused {
			clear(raw)
		} else {
			fallback = raw
		}
		if err != nil {
			return err
		}
		direct = true
		return nil
	})
	if err != nil || options == nil {
		clear(config)
		clear(fallback)
		return
	}
	defer clear(fallback)
	checkCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	// Scheduled rechecks never crowd out interactive work; a requested check
	// is interactive. An unclaimed background check that times out counts as
	// "no result this round" (VerifyUnavailable), never as a failure.
	priority := taskPriorityBackground
	if rule.Verify != nil && rule.Verify.Manual {
		priority = taskPriorityInteractive
	}
	checkCtx = withTaskPriority(checkCtx, priority)
	run := func(config []byte) executor.VerifyReport {
		report, err := verify(checkCtx, rule.UserID, config, *options)
		clear(config)
		if err != nil {
			return executor.VerifyReport{Code: executor.VerifyUnavailable}
		}
		return report
	}
	report := run(config)
	viaFront := false
	switch {
	case direct && report.Code == executor.VerifyEntryUnreachable:
		switch {
		case a.verifyExitReaches(checkCtx, key, target) == "unreachable":
			report = executor.VerifyReport{Code: executor.VerifyTargetDown, ElapsedMS: report.ElapsedMS}
		case fallback != nil:
			// The node is up, or the exit cannot tell, but took no connection
			// from the executor: check through the customer's front.
			report, viaFront = run(fallback), true
		default:
			report = executor.VerifyReport{Code: executor.VerifyUnavailable, ElapsedMS: report.ElapsedMS}
		}
	case report.Code == executor.VerifyTunnelFailed && !direct && a.verifyExitReaches(checkCtx, key, target) == "unreachable":
		report.Code = executor.VerifyTargetDown
	}
	now := time.Now().UnixMilli()
	var notices []verifyNotice
	_ = a.Store.Update(func(s *State) error {
		current, ok := LoadDoc[UserRule](s, "user_rules", key)
		if !ok || current.Verify == nil || current.Verify.State == "exempt" ||
			current.State != rule.State || *current.Verify != *rule.Verify {
			return nil
		}
		policy := relayVerifySettings(s)
		if policy != settings || relayVerifyConfig(&current, policy) != relayVerifyConfig(&rule, settings) ||
			!relayVerifyDue(s, current, policy, now) {
			return nil
		}
		passing := rule.Verify.State == "ok" || rule.Verify.State == "unchecked"
		tripped, alert := a.relayVerify.breaker(now, key, executor.VerifyBlocks(report.Code), passing, settings.BreakerPercent)
		if tripped {
			report = executor.VerifyReport{Code: executor.VerifyUnavailable, ElapsedMS: report.ElapsedMS}
		}
		applied := report
		current.Verify.Manual = false
		if direct && !viaFront {
			// A direct check has no relay UDP to try: keep the last result.
			applied.UDP = current.Verify.UDP
		}
		events := applyRuleVerify(s, &current, applied, policy, now)
		if viaFront {
			// Unreachable through the front is the customer's front, not the route.
			for i, event := range events {
				if event == "relay.verify.route_problem" {
					events[i] = "relay.verify.front_unreachable"
				}
			}
		}
		if report.Code == executor.VerifyOK {
			// The target is an MSBOOST node: a rule waiting for UDP opens it.
			_ = a.relayEnableUDP(s, &current)
		}
		if err := SaveDoc(s, "user_rules", key, current); err != nil {
			return err
		}
		if alert {
			_ = commerceAudit(s, "system", "relay.verify.breaker", current.ID)
		}
		for _, event := range events {
			_ = commerceAudit(s, "system", event, current.ID)
			if kind := ruleVerifyMail(event, policy.Donation); kind != "" {
				notices = append(notices, verifyNotice{userID: current.UserID, kind: kind, at: now})
			}
		}
		return nil
	})
	for _, notice := range notices {
		a.notifyRuleVerify(notice)
	}
}

// ruleVerifyMail is the mail a verification event sends, if any. While the
// policy only records, results are shown on the route page and nobody is
// mailed about a check that may still be wrong.
func ruleVerifyMail(event, mode string) string {
	if mode != "enforce" {
		return ""
	}
	switch event {
	case "relay.verify.failed":
		return "relay_verify_failed"
	case "relay.verify.refused":
		// The new rule is gone: there is nothing left to recheck.
		return "relay_verify_refused"
	case "relay.verify.paused":
		return "relay_verify_paused"
	}
	return ""
}

// notifyRuleVerify mails a user whose email address is verified; everyone
// also sees the state on the route page.
func (a *App) notifyRuleVerify(notice verifyNotice) {
	var config SMTPConfig
	email := ""
	send := false
	_ = a.Store.View(func(s *State) error {
		user := s.Users[notice.userID]
		if user == nil || user.EmailVerifiedAt == 0 || !smtpReady(s) {
			return nil
		}
		var err error
		config, err = getSMTP(s)
		email, send = user.Email, err == nil
		return nil
	})
	if !send {
		return
	}
	a.queuePasswordMail(func(ctx context.Context) {
		_ = a.sendAccountEmail(ctx, config, notice.userID, email, notice.kind, EmailData{EventAtLabel: emailTimeLabel(notice.at)})
	})
}

// verifyExitReaches is relayExitReachesTarget, or the stand-in a test set.
func (a *App) verifyExitReaches(ctx context.Context, key, target string) string {
	if probe := a.relayVerify.exitProbe; probe != nil {
		return probe(ctx, key, target)
	}
	return a.relayExitReachesTarget(ctx, key, target)
}

// relayExitReachesTarget asks the route's first exit to open a TCP connection
// to the user's node, telling a stopped node apart from a refused handshake.
// target is the address the check used, one of the rule's own targets; empty
// means the first of them. Results: reachable, unreachable or unknown.
func (a *App) relayExitReachesTarget(ctx context.Context, key, target string) string {
	var rule UserRule
	exitAgentID, exitDeployID := "", ""
	capable := false
	now := time.Now().UnixMilli()
	_ = a.Store.View(func(s *State) error {
		var ok bool
		rule, ok = LoadDoc[UserRule](s, "user_rules", key)
		route, routeOK := LoadDoc[Route](s, "routes", rule.RouteID)
		if !ok || !routeOK {
			return nil
		}
		exitIDs := route.Exit.AgentIDs
		if route.Type == "port_forward" || len(exitIDs) == 0 {
			exitIDs = []string{route.EntryAgentID}
		}
		exitAgentID = exitIDs[0]
		// segments: active-only (verifies through the exit that carries traffic now)
		for _, segment := range rule.Segments {
			if segment.AgentID == exitAgentID {
				rule.Segments = []RelaySegment{segment}
				exitDeployID = segment.effectiveRuleID(rule.ID)
				agent, found := LoadDoc[RelayAgent](s, "relay_agents", exitAgentID)
				capable = found && relayTargetProbeCapable(agent, now)
				break
			}
		}
		return nil
	})
	if !capable || exitDeployID == "" {
		return "unknown"
	}
	targets := relayVerifyTargets(rule)
	if target == "" && len(targets) > 0 {
		target = targets[0]
	}
	if !slices.Contains(targets, target) {
		return "unknown"
	}
	job, err := a.relayDiagnostics.begin("verify:"+rule.ID, exitDeployID, exitAgentID, target)
	if err != nil {
		return "unknown"
	}
	defer a.relayDiagnostics.end(job.id)
	timer := time.NewTimer(time.Until(job.expires))
	defer timer.Stop()
	var report relayruntime.TargetProbeResult
	select {
	case report = <-job.result:
	case <-timer.C:
		return "unknown"
	case <-ctx.Done():
		return "unknown"
	}
	switch report.Status {
	case "success":
		return "reachable"
	case "unavailable":
		return "unknown"
	}
	return "unreachable"
}

// relayVerifyView adds what a page needs to explain a rule's verification.
// While verification is off, members see nothing of an earlier result.
func relayVerifyView(s *State, out *RelayRuleView, rule UserRule, admin bool) {
	v := relayVerifySettings(s)
	if rule.Verify == nil || (v.Donation == "off" && !admin) {
		return
	}
	out.VerifyMode = v.Donation
	check := *rule.Verify
	check.PassedConfig, check.RequestGeneration = "", 0
	if !admin {
		check.ExemptReason = ""
	}
	if check.State == "failed" && v.Donation == "enforce" && check.FailedSince > 0 {
		out.VerifyPauseAt = check.FailedSince + int64(v.GraceHours)*time.Hour.Milliseconds()
	}
	out.Verify = &check
}

// relayVerifyNow asks for a check of one rule by its owner.
func (a *App) relayVerifyNow(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	if !a.allow("relay-verify:"+u.ID, 20, time.Hour) {
		commerceError(w, 429, errors.New("校验过于频繁，请稍后再试"))
		return
	}
	key := u.ID + ":" + r.PathValue("route")
	if a.relayVerify.busy(key) {
		commerceError(w, 409, errors.New("正在校验，请稍候"))
		return
	}
	now := time.Now().UnixMilli()
	err = a.Store.Update(func(s *State) error {
		rule, ok := LoadDoc[UserRule](s, "user_rules", key)
		if !ok || rule.UserID != u.ID || rule.State == "revoking" || rule.Verify == nil {
			return errors.New("没有可校验的线路配置")
		}
		if relayVerifySettings(s).Donation == "off" {
			return errors.New("中转校验未开启")
		}
		if rule.Verify.State == "exempt" {
			return errors.New("此线路不需要校验")
		}
		if rule.Verify.CheckedAt > now-verifyManualGap.Milliseconds() {
			return errors.New("刚刚校验过，请两分钟后再试")
		}
		rule.Verify.RequestGeneration++
		rule.Verify.NextAt, rule.Verify.Manual = now, true
		if rule.Verify.State == "pending" {
			rule.Verify.Retries = 0
		}
		return SaveDoc(s, "user_rules", key, rule)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	a.relayVerify.wake()
	WriteJSON(w, 202, map[string]any{"ok": true})
}

// relayAdminVerify lets an administrator recheck, exempt (with a reason) or
// stop exempting one rule.
func (a *App) relayAdminVerify(w http.ResponseWriter, r *http.Request) {
	u, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Action == "exempt" && (utf8.RuneCountInString(in.Reason) < 2 || utf8.RuneCountInString(in.Reason) > 200 || strings.ContainsAny(in.Reason, "\x00\r\n")) {
		commerceError(w, 400, errors.New("豁免原因需为 2–200 个字，不能换行"))
		return
	}
	now := time.Now().UnixMilli()
	var out RelayRuleView
	err = a.Store.Update(func(s *State) error {
		key, rule, ok := relayRequestRule(s, r, u, true)
		if !ok || rule.State == "revoking" {
			return errors.New("规则不存在或已在撤销")
		}
		if rule.Verify == nil {
			rule.Verify = &RuleVerify{State: "unchecked"}
		}
		action := ""
		switch in.Action {
		case "recheck":
			if rule.Verify.State == "exempt" {
				return errors.New("请先取消豁免")
			}
			rule.Verify.RequestGeneration++
			rule.Verify.NextAt, rule.Verify.Manual, action = now, true, "relay.verify.recheck"
		case "exempt":
			if rule.Verify.State == "paused" && rule.State == "paused" {
				relayResumeRule(&rule)
				relayRefreshPolicy(s, &rule)
			}
			rule.Verify.RequestGeneration++
			rule.Verify.Manual = false
			rule.Verify.State, rule.Verify.ExemptReason, rule.Verify.PausedAt, rule.Verify.NextAt = "exempt", in.Reason, 0, 0
			action = "relay.verify.exempt"
		case "unexempt":
			if rule.Verify.State != "exempt" {
				return errors.New("此规则没有豁免")
			}
			rule.Verify.State, rule.Verify.ExemptReason, rule.Verify.FailedSince, rule.Verify.Retries, rule.Verify.NextAt = "unchecked", "", 0, 0, now
			action = "relay.verify.unexempt"
		default:
			return errors.New("不支持的校验操作")
		}
		if err := SaveDoc(s, "user_rules", key, rule); err != nil {
			return err
		}
		out = relayRuleView(s, rule, true, now)
		return commerceAudit(s, u.ID, action, rule.ID)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	a.relayVerify.wake()
	WriteJSON(w, 200, out)
}
