package control

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// GOST download acceleration on the control plane: the mirror list setting,
// per-executor push and relay priority, the passive download statistics and
// the administrator's mirror liveness probe.

const (
	gostStatsCollection = "gost_download_stats"
	gostStatsRetain     = 500
	gostStatsSlack      = 50
	// A preferred executor with a free slot gets relay installs for this
	// long before a normal executor may take them.
	relayPreferredGrace = 2 * time.Second
)

// relayInstallKind lists the kinds that install GOST on a customer server.
func relayInstallKind(request executor.Request) bool {
	kind := request.Kind
	if kind == "relay-manage" {
		return request.Manage != nil && request.Manage.Action == "upgrade"
	}
	return kind == "relay" || kind == "relay-code" || kind == "front"
}

// gostMirrorSettings reads the administrator's ordered prefix list. An
// invalid stored value reads as empty, which means the executor defaults.
func gostMirrorSettings(s *State) []string {
	var list []string
	switch v := s.Settings["gostMirrors"].(type) {
	case []string:
		list = v
	case []any:
		for _, item := range v {
			text, ok := item.(string)
			if !ok {
				return []string{}
			}
			list = append(list, text)
		}
	}
	normalized, err := executor.NormalizeGostMirrors(list)
	if err != nil {
		return []string{}
	}
	return normalized
}

type gostStatEvent struct {
	ID         string                 `json:"id"`
	TaskID     string                 `json:"taskId"`
	ExecutorID string                 `json:"executorId"`
	Kind       string                 `json:"kind"`
	Source     string                 `json:"source"`
	Attempts   []executor.GostAttempt `json:"attempts,omitempty"`
	DurationMs int64                  `json:"durationMs"`
	CreatedAt  int64                  `json:"createdAt"`
}

// validGostDownload accepts only the closed vocabulary; the report holds no
// address, password or configuration.
func validGostDownload(request executor.Request, report *executor.GostDownloadReport) error {
	if report == nil {
		return nil
	}
	if !relayInstallKind(request) {
		return errors.New("该任务不接受 GOST 下载报告")
	}
	if report.Source != "" && !executor.ValidGostSource(report.Source) || len(report.Attempts) > 2*executor.MaxGostMirrors+4 || report.DurationMs < 0 || report.DurationMs > int64(time.Hour/time.Millisecond) {
		return errors.New("GOST 下载报告无效")
	}
	for _, attempt := range report.Attempts {
		if !executor.ValidGostSource(attempt.Source) || !executor.ValidGostAttemptResult(attempt.Result) {
			return errors.New("GOST 下载报告无效")
		}
	}
	return nil
}

func validMirrorProbe(kind string, results []executor.MirrorProbeResult) error {
	if len(results) == 0 {
		return nil
	}
	if kind != "gost-mirror-probe" || len(results) > executor.MaxGostMirrors {
		return errors.New("该任务不接受加速站点测结果")
	}
	for _, item := range results {
		if executor.ValidGostMirror(item.Mirror) != nil || item.Ms < 0 || item.Ms > 60000 || item.Status < 0 || item.Status > 599 || !slices.Contains([]string{"", "http", "html", "err", "timeout"}, item.Reason) || item.OK != (item.Reason == "") {
			return errors.New("加速站点测结果无效")
		}
	}
	return nil
}

func recordGostStat(s *State, task Task, executorID string, report *executor.GostDownloadReport, now int64) error {
	if report == nil {
		return nil
	}
	event := gostStatEvent{ID: ID(), TaskID: task.ID, ExecutorID: executorID, Kind: task.Kind, Source: report.Source, Attempts: report.Attempts, DurationMs: report.DurationMs, CreatedAt: now}
	if err := SaveDoc(s, gostStatsCollection, event.ID, event); err != nil {
		return err
	}
	pruneBounded(s, gostStatsCollection, gostStatsRetain, gostStatsSlack)
	return nil
}

type gostSourceStats struct {
	Source        string         `json:"source"`
	Hits          int            `json:"hits"`
	Attempts      int            `json:"attempts"`
	Successes     int            `json:"successes"`
	SuccessRate   float64        `json:"successRate"`
	AvgDurationMs int64          `json:"avgDurationMs"`
	Failures      map[string]int `json:"failures"`
	Alert         bool           `json:"alert,omitempty"`
}

// summarizeGost aggregates per source: how often it ended a download, how
// often it was tried and succeeded, and the failure words seen.
func summarizeGost(events []gostStatEvent) []gostSourceStats {
	by := map[string]*gostSourceStats{}
	durations := map[string]int64{}
	get := func(source string) *gostSourceStats {
		if by[source] == nil {
			by[source] = &gostSourceStats{Source: source, Failures: map[string]int{}}
		}
		return by[source]
	}
	for _, event := range events {
		if event.Source != "" {
			stat := get(event.Source)
			stat.Hits++
			durations[event.Source] += event.DurationMs
		}
		for _, attempt := range event.Attempts {
			stat := get(attempt.Source)
			stat.Attempts++
			if attempt.Result == "ok" {
				stat.Successes++
			} else {
				stat.Failures[attempt.Result]++
			}
		}
		// The remote cache is a hit without an attempt line.
		if event.Source == "cache" {
			stat := get("cache")
			stat.Attempts++
			stat.Successes++
		}
	}
	out := make([]gostSourceStats, 0, len(by))
	for source, stat := range by {
		if stat.Attempts > 0 {
			stat.SuccessRate = float64(stat.Successes) / float64(stat.Attempts)
		}
		if stat.Hits > 0 {
			stat.AvgDurationMs = durations[source] / int64(stat.Hits)
		}
		out = append(out, *stat)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

// gostMirrorAlerts flags a mirror whose last five real fallbacks all failed,
// or that served wrong content (sha) or HTTP errors three times among them.
func gostMirrorAlerts(events []gostStatEvent) map[string]bool {
	recent := map[string][]string{}
	for i := len(events) - 1; i >= 0; i-- {
		for _, attempt := range events[i].Attempts {
			if len(attempt.Source) > 7 && attempt.Source[:7] == "mirror:" && len(recent[attempt.Source]) < 5 {
				recent[attempt.Source] = append(recent[attempt.Source], attempt.Result)
			}
		}
	}
	alerts := map[string]bool{}
	for source, results := range recent {
		failed, bad := 0, 0
		for _, result := range results {
			if result != "ok" {
				failed++
			}
			if result == "sha" || result == "http" {
				bad++
			}
		}
		if len(results) == 5 && failed == 5 || bad >= 3 {
			alerts[source] = true
		}
	}
	return alerts
}

func (t *TaskService) gostStats(w http.ResponseWriter, r *http.Request) {
	if _, status, err := t.app.adminWithStatus(r); err != nil {
		Fail(w, status, err.Error())
		return
	}
	var events []gostStatEvent
	if err := t.app.Store.View(func(s *State) error { events = ListDocs[gostStatEvent](s, gostStatsCollection); return nil }); err != nil {
		Fail(w, 500, "统计读取失败")
		return
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].CreatedAt != events[j].CreatedAt {
			return events[i].CreatedAt < events[j].CreatedAt
		}
		return events[i].ID < events[j].ID
	})
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	var day []gostStatEvent
	for _, event := range events {
		if event.CreatedAt >= cutoff {
			day = append(day, event)
		}
	}
	last := events
	if len(last) > 20 {
		last = last[len(last)-20:]
	}
	alerts := gostMirrorAlerts(events)
	mark := func(stats []gostSourceStats) []gostSourceStats {
		for i := range stats {
			stats[i].Alert = alerts[stats[i].Source]
		}
		return stats
	}
	alerted := []string{}
	for source := range alerts {
		alerted = append(alerted, source)
	}
	sort.Strings(alerted)
	WriteJSON(w, 200, map[string]any{"last24h": mark(summarizeGost(day)), "last20": mark(summarizeGost(last)), "recent": last, "alerts": alerted, "retained": len(events)})
}

// probeGostMirrors asks one online executor that declared the capability to
// fetch the first kilobyte of the pinned archive through each mirror. It
// shows only that executor's view; real fallbacks are the reliable signal.
func (t *TaskService) probeGostMirrors(w http.ResponseWriter, r *http.Request) {
	admin, status, err := t.app.adminWithStatus(r)
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	if !t.app.allow("gost-probe:"+admin.ID, 5, time.Minute) {
		Fail(w, 429, "点测过于频繁，请一分钟后再试")
		return
	}
	id := r.PathValue("id")
	now := time.Now()
	result := make(chan executor.Result, 1)
	job := Task{ID: ID(), UserID: admin.ID, Kind: "gost-mirror-probe", State: "queued", Phase: "queued", Message: "等待执行机点测加速站", CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}
	envelope := &taskEnvelope{Job: executor.Job{ID: job.ID, Lease: ID(), Request: executor.Request{Kind: "gost-mirror-probe"}, Deadline: now.Add(20 * time.Second).UnixMilli()}, UserID: admin.ID, QueuedAt: now, Result: result, TargetAgent: id}
	err = t.app.Store.Update(func(s *State) error {
		record, ok := LoadDoc[ExecutorRecord](s, "executors", id)
		if !ok || !executorOnline(record, now) || !slices.Contains(record.Capabilities, executor.GostAccelerateCapability) {
			return errors.New("执行机不在线或版本不支持加速站点测，请先升级执行机")
		}
		envelope.Job.GostMirrors = gostMirrorSettings(s)
		if err := SaveDoc(s, "tasks", job.ID, job); err != nil {
			return err
		}
		return saveTaskOperation(s, envelope)
	})
	if err != nil {
		Fail(w, 409, err.Error())
		return
	}
	t.mu.Lock()
	t.envelopes[job.ID] = envelope
	t.mu.Unlock()
	select {
	case out := <-result:
		if out.State != "succeeded" {
			Fail(w, 502, "点测未完成")
			return
		}
		WriteJSON(w, 200, map[string]any{"results": out.MirrorProbe, "note": "此检测仅代表所选执行机视角存活，国内实效以真实任务被动统计为准"})
	case <-time.After(22 * time.Second):
		t.withdrawUnclaimed(job.ID)
		Fail(w, 504, "点测超时，请稍后再试")
	case <-r.Context().Done():
		t.withdrawUnclaimed(job.ID)
	}
}

// preferredFreeLocked reports whether another online, active, capable
// executor marked preferred still has a free normal slot. Callers hold t.mu.
func (t *TaskService) preferredFreeLocked(executors []ExecutorRecord, caller string, e *taskEnvelope, now time.Time) bool {
	need := requiredCapabilities(e.Job.Request)
	for _, record := range executors {
		if record.ID == caller || record.RelayPriority != "preferred" || !executorOnline(record, now) || !capabilitiesSatisfy(record.Capabilities, need) {
			continue
		}
		if t.claimedLocked(record.ID, false) < max(record.Slots, 1) {
			return true
		}
	}
	return false
}
