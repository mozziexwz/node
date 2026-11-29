package control

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// An unclaimed envelope waits at most this long (never past its Deadline).
// Nothing ran on the server, so it ends as a retryable queue_timeout.
const taskQueueLimit = 5 * time.Minute

// Claim priority: interactive work always goes first. Only route checks
// scheduled by the verify loop itself are background work; every other kind,
// including a check a user or administrator asked for, is interactive.
const (
	taskPriorityInteractive = 0
	taskPriorityBackground  = 1
)

// taskProgressLimit bounds phase updates per task.
const taskProgressLimit = 20

type taskPriorityKey struct{}

func withTaskPriority(ctx context.Context, priority int) context.Context {
	return context.WithValue(ctx, taskPriorityKey{}, priority)
}

func taskPriorityFrom(ctx context.Context) int {
	if p, ok := ctx.Value(taskPriorityKey{}).(int); ok {
		return p
	}
	return taskPriorityInteractive
}

// quickLaneKind lists the short read-only jobs a quick lane may claim.
func quickLaneKind(kind string) bool { return kind == "fingerprint" || kind == "gost-mirror-probe" }

// taskResponse adds read-only queue facts computed from memory. They are
// never persisted and never accepted in a request body.
type taskResponse struct {
	Task
	QueuePosition *int  `json:"queuePosition,omitempty"`
	ExecutorsBusy *bool `json:"executorsBusy,omitempty"`
}

func taskClaimMessage(kind string) string {
	switch kind {
	case "dd":
		return "执行机已领取，正在准备 DD；完成前请勿重复提交"
	case "deploy":
		return "执行机已领取，正在安装节点"
	case "upgrade":
		return "执行机已领取，正在升级节点"
	}
	return "执行机已领取，正在执行"
}

// Progress phases reuse executor.ValidPhase names, plus "reboot" for the DD
// restart submission, which has no result phase of its own.
var taskProgressPhases = map[string][]string{
	"deploy":       {"ssh_connect", "preflight", "install", "self_test"},
	"upgrade":      {"ssh_connect", "preflight", "install", "self_test"},
	"dd":           {"ssh_connect", "prepare", "reboot"},
	"relay":        {"ssh_connect", "preflight", "install", "self_test", "verify"},
	"relay-code":   {"ssh_connect", "preflight", "install", "self_test", "verify"},
	"front":        {"ssh_connect", "preflight", "install", "self_test"},
	"relay-verify": {"verify"},
}

var taskProgressMessages = map[string]string{
	"ssh_connect": "执行机正在连接服务器 SSH",
	"preflight":   "正在检查服务器系统",
	"install":     "正在安装，完成前请勿重复提交",
	"self_test":   "正在自测服务与连通性",
	"prepare":     "正在准备 DD 重装，完成前请勿重复提交",
	"reboot":      "正在提交重启，完成前请勿重复提交",
	"verify":      "正在校验中转目标",
}

// executorSlotsFromRequest reads the declared parallel slots; older
// executors declare none and run one job at a time.
func executorSlotsFromRequest(r *http.Request) int {
	n, err := strconv.Atoi(r.Header.Get(executor.ExecutorSlotsHeader))
	if err != nil || n < 1 || n > executor.MaxExecutorSlots {
		return 1
	}
	return n
}

func executorOnline(record ExecutorRecord, now time.Time) bool {
	return record.Status == "active" && record.LastSeenAt > now.Add(-90*time.Second).UnixMilli()
}

// envelopeWaiting is an unclaimed envelope that may still be claimed.
func envelopeWaiting(e *taskEnvelope, now time.Time) bool {
	return e.AgentID == "" && now.UnixMilli() < e.Job.Deadline && now.Sub(e.QueuedAt) < taskQueueLimit
}

// claimedNormalLocked counts the slot-bound jobs an executor holds; quick
// lane jobs are counted separately. Callers hold t.mu.
func (t *TaskService) claimedLocked(agentID string, quick bool) int {
	n := 0
	for _, e := range t.envelopes {
		if e.AgentID == agentID && !e.ClaimedAt.IsZero() && quickLaneKind(e.Job.Request.Kind) == quick {
			n++
		}
	}
	return n
}

func envelopeBefore(a, b *taskEnvelope) bool {
	if a.Priority != b.Priority {
		return a.Priority < b.Priority
	}
	if !a.QueuedAt.Equal(b.QueuedAt) {
		return a.QueuedAt.Before(b.QueuedAt)
	}
	return a.Job.ID < b.Job.ID
}

// queueInfoLocked reports how many claimable envelopes the same executors
// would serve before this one, and whether every executor able to run it is
// at its slot limit. Callers hold t.mu.
func (t *TaskService) queueInfoLocked(id string, executors []ExecutorRecord, now time.Time) (int, bool, bool) {
	e := t.envelopes[id]
	if e == nil || !envelopeWaiting(e, now) {
		return 0, false, false
	}
	need := requiredCapabilities(e.Job.Request)
	var able []ExecutorRecord
	for _, record := range executors {
		if executorOnline(record, now) && capabilitiesSatisfy(record.Capabilities, need) {
			able = append(able, record)
		}
	}
	quick := quickLaneKind(e.Job.Request.Kind)
	position := 0
	for _, other := range t.envelopes {
		if other == e || !envelopeWaiting(other, now) || quickLaneKind(other.Job.Request.Kind) != quick || !envelopeBefore(other, e) {
			continue
		}
		otherNeed := requiredCapabilities(other.Job.Request)
		shared := false
		for _, record := range able {
			if capabilitiesSatisfy(record.Capabilities, otherNeed) {
				shared = true
				break
			}
		}
		if shared {
			position++
		}
	}
	busy := len(able) > 0
	for _, record := range able {
		limit := max(record.Slots, 1)
		if quick {
			limit = 1
		}
		if t.claimedLocked(record.ID, quick) < limit {
			busy = false
			break
		}
	}
	return position, busy, true
}

// withQueue builds responses with live queue facts for queued tasks.
func (t *TaskService) withQueue(tasks []Task, executors []ExecutorRecord) []taskResponse {
	now := time.Now()
	out := make([]taskResponse, len(tasks))
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, task := range tasks {
		out[i] = taskResponse{Task: task}
		if task.State != "queued" {
			continue
		}
		if position, busy, ok := t.queueInfoLocked(task.ID, executors, now); ok {
			out[i].QueuePosition, out[i].ExecutorsBusy = &position, &busy
		}
	}
	return out
}

// progress records an executor's step boundary. The phase must belong to the
// task kind; the message is the server's fixed text. Late reports never move
// a finished or result-waiting task backwards.
func (t *TaskService) progress(w http.ResponseWriter, r *http.Request) {
	a, err := t.executorAuth(r)
	if err != nil {
		agentAuthFail(w, err, "执行机令牌无效")
		return
	}
	var in struct {
		TaskID string `json:"taskId"`
		Lease  string `json:"lease"`
		Phase  string `json:"phase"`
	}
	if Decode(r, &in) != nil {
		Fail(w, 400, "进度格式无效")
		return
	}
	t.mu.Lock()
	e := t.envelopes[in.TaskID]
	if e == nil || e.AgentID != a.ID || e.Job.Lease != in.Lease || e.ClaimedAt.IsZero() {
		t.mu.Unlock()
		Fail(w, 409, "任务租约不符")
		return
	}
	if !slices.Contains(taskProgressPhases[e.Job.Request.Kind], in.Phase) {
		t.mu.Unlock()
		Fail(w, 400, "任务阶段无效")
		return
	}
	if e.Progress >= taskProgressLimit {
		t.mu.Unlock()
		Fail(w, 429, "任务阶段更新过多")
		return
	}
	e.Progress++
	t.mu.Unlock()
	ignored := false
	err = t.app.Store.Update(func(s *State) error {
		o, ok := LoadDoc[taskOperation](s, "task_operations", in.TaskID)
		if !ok || o.AgentID != a.ID || o.LeaseHash != taskHash([]byte(in.Lease)) {
			return errProgressLease
		}
		job, ok := LoadDoc[Task](s, "tasks", in.TaskID)
		if !ok || job.State != "running" || job.Phase == "waiting_result" {
			ignored = true
			return nil
		}
		job.Phase, job.Message, job.UpdatedAt = in.Phase, taskProgressMessages[in.Phase], time.Now().UnixMilli()
		return SaveDoc(s, "tasks", job.ID, job)
	})
	switch {
	case errors.Is(err, errProgressLease):
		Fail(w, 409, "任务租约不符")
	case err != nil:
		Fail(w, 503, "进度暂不可保存")
	default:
		WriteJSON(w, 200, map[string]bool{"ok": true, "ignored": ignored})
	}
}

var errProgressLease = errors.New("progress lease mismatch")
