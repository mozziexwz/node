import { useEffect, useState } from "react";
import { Save } from "lucide-react";
import { post, RecordData } from "./api";
import {
  Badge,
  Button,
  Check,
  CopyButton,
  ErrorNotice,
  Field,
  Modal,
  Notice,
  date,
  useData,
} from "./ui";

export type AgentUpgradeRecord = {
  requestId: string;
  role: string;
  agentId: string;
  agentName?: string;
  fromVersion?: string;
  targetVersion: string;
  state: string;
  phase?: string;
  activeTasks?: number;
  rolledBack?: boolean;
  errorCode?: string;
  message?: string;
  createdBy?: string;
  createdAt?: number;
  updatedAt?: number;
  finishedAt?: number;
  batchId?: string;
};

export type AgentUpgradeBatch = {
  id: string;
  role: string;
  targetVersion: string;
  queue?: string[];
  currentAgentId?: string;
  completed?: string[];
  failedAgentId?: string;
  status: string;
  pauseReason?: string;
  acknowledgeRestart?: boolean;
  createdBy?: string;
  createdAt?: number;
  updatedAt?: number;
};

export type AgentUpgradeMeta = {
  settings?: {
    enabled?: boolean;
    batchEnabled?: boolean;
  };
  panelVersion?: string;
  targetVersion?: string;
  panelEligible?: boolean;
  activeBatch?: AgentUpgradeBatch | null;
  activeBatches?: AgentUpgradeBatch[];
};

export function isActiveUpgradeState(state?: string): boolean {
  return (
    state === "queued" ||
    state === "draining" ||
    state === "downloading" ||
    state === "installing"
  );
}

export function upgradeStateInfo(rec: AgentUpgradeRecord): {
  label: string;
  tone: string;
} {
  switch (rec.state) {
    case "queued":
      return { label: "等待节点领取", tone: "orange" };
    case "draining":
      return {
        label:
          rec.activeTasks && rec.activeTasks > 0
            ? `排空中（剩 ${rec.activeTasks} 任务）`
            : "排空中",
        tone: "orange",
      };
    case "downloading":
      return { label: "下载验签中", tone: "orange" };
    case "installing":
      return { label: "安装重启中", tone: "orange" };
    case "succeeded":
      return { label: "升级成功", tone: "green" };
    case "failed":
      return {
        label: rec.rolledBack ? "失败已回滚" : "升级失败",
        tone: "red",
      };
    case "timeout_unknown":
      return { label: "超时状态不明", tone: "red" };
    case "cancelled":
      return { label: "已取消", tone: "" };
    default:
      return { label: rec.state || "未知", tone: "" };
  }
}

export function AgentUpgradeSettings({ onSaved }: { onSaved: () => void }) {
  const { data, error, loading, reload } = useData("/api/admin/agent-upgrades");
  const [enabled, setEnabled] = useState(false);
  const [batchEnabled, setBatchEnabled] = useState(false);
  const [ready, setReady] = useState(false);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [failure, setFailure] = useState("");

  useEffect(() => {
    if (data) {
      const s = data.settings || {};
      setEnabled(!!s.enabled);
      setBatchEnabled(!!s.enabled && !!s.batchEnabled);
      setReady(true);
    }
  }, [data]);

  if (loading && !ready) return <Notice>正在读取 Agent 一键升级设置…</Notice>;
  if (!ready) return <ErrorNotice error={error || "Agent 一键升级设置读取失败"} />;

  const panelVersion = String(data?.panelVersion || "dev");
  const targetVersion = String(data?.targetVersion || "");
  const panelEligible = !!data?.panelEligible;
  const activeCount = ((data?.upgrades || []) as AgentUpgradeRecord[]).filter(
    (u) => isActiveUpgradeState(u.state) || u.state === "timeout_unknown",
  ).length;

  return (
    <form
      onSubmit={async (e) => {
        e.preventDefault();
        if (busy) return;
        setBusy(true);
        setFailure("");
        setMessage("");
        try {
          await post(
            "/api/admin/settings",
            {
              agentUpgrade: {
                enabled,
                batchEnabled: enabled && batchEnabled,
              },
            },
            "PUT",
          );
          setMessage("Agent 一键升级设置已保存");
          reload();
          onSaved();
        } catch (err) {
          setFailure((err as Error).message);
        } finally {
          setBusy(false);
        }
      }}
    >
      <Notice>
        面板一键升级允许管理员直接从「控制执行机」或「节点」列表把旧版 Agent
        原地升级到与当前面板一致的正式发布版本。每次升级由目标主机上的本机受限更新器从官方发布源下载，并执行
        Ed25519 发布签名与 SHA-256 校验；验收失败自动回滚。
      </Notice>
      <div className="mt16">
        {panelEligible ? (
          <Notice tone="green">
            当前面板版本 <code>{panelVersion}</code>{" "}
            可作为一键升级目标版本（<code>{targetVersion}</code>）。
            {activeCount > 0 ? ` 当前有 ${activeCount} 台 Agent 处于升级或待核实状态。` : ""}
          </Notice>
        ) : (
          <Notice tone="orange">
            当前面板版本为 <code>{panelVersion}</code>
            （非正式版本或低于 v2.20.0），暂不可作为面板一键升级的目标版本。部署正式版面板后生效。
          </Notice>
        )}
      </div>
      <div className="setting-list mt16">
        <Check
          label="开启单台 Agent 面板一键升级（默认关闭；旧版节点需先通过 SSH 原地升级至 v2.20.0+）"
          checked={enabled}
          onChange={(e) => {
            const next = e.target.checked;
            setEnabled(next);
            if (!next) setBatchEnabled(false);
          }}
        />
        <Check
          label="开启批量顺序升级（每次仅升级一台，任一节点失败或超时自动暂停剩余队列；建议先完成单台灰度验证）"
          checked={enabled && batchEnabled}
          disabled={!enabled}
          onChange={(e) => setBatchEnabled(e.target.checked)}
        />
      </div>
      <p className="muted mt16">
        执行机升级期间会暂停接单并最多等待 60 分钟优雅排空在跑任务；中转节点升级会重启本地中转进程并短暂中断现有连接（约
        2–5 秒），发起前须人工确认维护窗口。升级或未知状态期间会自动阻断整站停站备份。
      </p>
      {failure && (
        <div className="mt16">
          <Notice tone="red">{failure}</Notice>
        </div>
      )}
      {message && (
        <div className="mt16">
          <Notice tone="green">{message}</Notice>
        </div>
      )}
      <div className="form-actions mt16">
        <span className="save-meta">
          {enabled
            ? batchEnabled
              ? "已开启单台与批量顺序升级"
              : "仅开启单台灰度升级"
            : "当前未开启面板一键升级"}
        </span>
        <Button type="submit" primary disabled={busy}>
          <Save size={15} />
          {busy ? "正在保存…" : "保存"}
        </Button>
      </div>
    </form>
  );
}

export function AgentVersionCell({
  row,
  upgradeMeta,
  onCancel,
  onResolve,
}: {
  row: RecordData;
  upgradeMeta?: AgentUpgradeMeta;
  onCancel: (row: RecordData) => void;
  onResolve: (row: RecordData) => void;
}) {
  const latest = row.latestUpgrade as AgentUpgradeRecord | undefined;
  const info = latest ? upgradeStateInfo(latest) : null;
  const showSshHint =
    !latest &&
    !!upgradeMeta?.settings?.enabled &&
    !!upgradeMeta?.panelEligible &&
    !row.upgradeSupported &&
    !!row.online;

  return (
    <div>
      <div>
        <span>{row.version || "—"}</span>
        {row.upgradeAvailable && <Badge tone="orange">待升级</Badge>}
        {latest && info && (
          <>
            {" "}
            <Badge tone={info.tone}>{info.label}</Badge>
          </>
        )}
      </div>
      {latest &&
        (latest.state === "failed" ||
          latest.state === "timeout_unknown" ||
          latest.state === "draining") &&
        latest.message && (
          <div className="mt8">
            <small className="muted">
              {latest.targetVersion ? `→ ${latest.targetVersion}：` : ""}
              {latest.message}
            </small>
          </div>
        )}
      {latest && (latest.state === "queued" || latest.state === "draining") && (
        <div className="actions mt8">
          <Button className="small" onClick={() => onCancel(row)}>
            取消升级
          </Button>
        </div>
      )}
      {latest && latest.state === "timeout_unknown" && (
        <div className="actions mt8">
          <Button className="small danger" onClick={() => onResolve(row)}>
            核实解除
          </Button>
        </div>
      )}
      {showSshHint && (
        <div className="mt8">
          <small className="muted">需先 SSH 原地升级至 v2.20.0+</small>
        </div>
      )}
    </div>
  );
}

export function AgentBatchBanner({
  batch,
  rows,
  busy,
  onResume,
  multiple,
  onCancel,
}: {
  batch?: AgentUpgradeBatch | null;
  rows: RecordData[];
  busy: boolean;
  multiple?: boolean;
  onResume: (batchId: string, completed?: string) => void;
  onCancel: (batchId: string) => void;
}) {
  const [confirmed, setConfirmed] = useState("");
  if (!batch || (batch.status !== "running" && batch.status !== "paused"))
    return null;
  const nameOf = (id?: string) => {
    if (!id) return "—";
    const found = rows.find((r) => r.id === id);
    return found?.name || id;
  };
  const failed = rows.find((r) => r.id === batch.failedAgentId);
  const atTarget = failed && failed.version === batch.targetVersion;
  const completedCount = (batch.completed || []).length;
  const queuedCount = (batch.queue || []).length;
  const totalCount =
    completedCount +
    queuedCount +
    (batch.currentAgentId ? 1 : 0);

  return (
    <div className="mt16">
      <Notice tone={batch.status === "paused" ? "red" : "orange"}>
        <div className="between wrap">
          <div>
            <strong>
              {batch.status === "paused"
                ? "批量顺序升级已暂停"
                : "批量顺序升级进行中"}
            </strong>{" "}
            · 目标版本 <code>{batch.targetVersion}</code> · 已完成{" "}
            {completedCount}/{totalCount}
            {batch.currentAgentId
              ? ` · 当前：${nameOf(batch.currentAgentId)}`
              : ""}
            {queuedCount > 0 ? ` · 待执行：${queuedCount} 台` : ""}
            {batch.status === "paused" && batch.pauseReason && (
              <div className="mt8">
                暂停原因（{nameOf(batch.failedAgentId)}）：{batch.pauseReason}
              </div>
            )}
          </div>
          <div className="actions">
            {batch.status === "paused" && atTarget && (
              <Check
                label={`已人工核实 ${nameOf(batch.failedAgentId)} 完成升级并正常运行`}
                checked={confirmed === batch.failedAgentId}
                onChange={(e) => setConfirmed(e.target.checked ? failed.id : "")}
              />
            )}
            {batch.status === "paused" && (
              <Button
                primary
                className="small"
                disabled={busy || multiple || (atTarget && confirmed !== batch.failedAgentId)}
                onClick={() => onResume(batch.id, atTarget ? batch.failedAgentId : undefined)}
              >
                {atTarget ? "确认已完成并继续" : batch.failedAgentId ? "重试失败节点并继续" : "继续剩余"}
              </Button>
            )}
            <Button
              className="small"
              disabled={busy}
              onClick={() => onCancel(batch.id)}
            >
              取消剩余
            </Button>
          </div>
        </div>
      </Notice>
    </div>
  );
}

export function SingleUpgradeModal({
  kind,
  row,
  targetVersion,
  linkedRoutes = [],
  affectedRules = 0,
  onClose,
  onSuccess,
}: {
  kind: "executors" | "agents";
  row: RecordData;
  targetVersion: string;
  linkedRoutes?: RecordData[];
  affectedRules?: number;
  onClose: () => void;
  onSuccess: (msg: string) => void;
}) {
  const isRelay = kind === "agents";
  const [ackRestart, setAckRestart] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    if (busy) return;
    if (isRelay && !ackRestart) {
      setError("请先勾选确认维护窗口与短暂断流风险");
      return;
    }
    setBusy(true);
    setError("");
    try {
      const url = isRelay
        ? `/api/admin/relay-agents/${encodeURIComponent(row.id)}/upgrade`
        : `/api/admin/executors/${encodeURIComponent(row.id)}/upgrade`;
      const body = isRelay ? { acknowledgeRestart: true } : {};
      await post(url, body);
      onSuccess(
        `已向${isRelay ? "节点" : "执行机"}“${row.name}”下发一键升级指令（${row.version || "当前版本"} → ${targetVersion}）。`,
      );
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      title={`一键升级${isRelay ? "中转节点" : "执行机"}：${row.name}`}
      onClose={onClose}
    >
      <ErrorNotice error={error} />
      <p>
        目标变更：<code>{row.version || "—"}</code> →{" "}
        <code>{targetVersion}</code>
      </p>
      {isRelay ? (
        <>
          <div className="mt16">
            <Notice tone="orange">
              此节点当前关联 <strong>{linkedRoutes.length}</strong> 条隧道，影响{" "}
              <strong>{affectedRules}</strong>{" "}
              条用户中转规则（含待退出和待切换）。升级期间中转服务会重启，现有连接将短暂中断（约
              2–5 秒）；验收失败会自动回滚到旧版。
            </Notice>
          </div>
          <div className="mt16">
            <Check
              checked={ackRestart}
              onChange={(e) => setAckRestart(e.target.checked)}
              label="已选择维护窗口，已知悉现有连接将短暂中断（约 2–5 秒）"
            />
          </div>
        </>
      ) : (
        <div className="mt16">
          <Notice>
            当前运行任务槽位：
            <strong>
              {Number(row.activeTasks || 0)} / {Number(row.slots || 1)}
            </strong>
            。升级期间执行机将暂停领取新任务，并最多等待 60
            分钟让在跑任务及结果回传完成，随后自动下载验签、安装重启并验收；失败自动回滚。排空期间可随时点击「取消升级」。
          </Notice>
        </div>
      )}
      <div className="form-actions mt16">
        <Button disabled={busy} onClick={onClose}>
          取消
        </Button>
        <Button
          primary
          disabled={busy || (isRelay && !ackRestart)}
          onClick={() => void submit()}
        >
          {busy ? "正在提交…" : "开始一键升级"}
        </Button>
      </div>
    </Modal>
  );
}

export function BatchUpgradeModal({
  kind,
  selectedRows,
  targetVersion,
  agentLinkedRoutes,
  agentRuleCount,
  onClose,
  onSuccess,
}: {
  kind: "executors" | "agents";
  selectedRows: RecordData[];
  targetVersion: string;
  agentLinkedRoutes?: (agentId: string) => RecordData[];
  agentRuleCount?: (agentIds: string[]) => number;
  onClose: () => void;
  onSuccess: (msg: string) => void;
}) {
  const isRelay = kind === "agents";
  const [ackRestart, setAckRestart] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const totalAffectedRules = isRelay && agentRuleCount
    ? agentRuleCount(selectedRows.map((r) => r.id))
    : 0;

  async function submit() {
    if (busy) return;
    if (isRelay && !ackRestart) {
      setError("请先勾选确认维护窗口与短暂断流风险");
      return;
    }
    setBusy(true);
    setError("");
    try {
      await post("/api/admin/agent-upgrades/batch", {
        role: isRelay ? "relay" : "executor",
        agentIds: selectedRows.map((r) => r.id),
        acknowledgeRestart: isRelay ? true : false,
      });
      onSuccess(
        `已发起 ${selectedRows.length} 台${isRelay ? "中转节点" : "执行机"}的批量顺序升级（目标版本 ${targetVersion}）。`,
      );
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      title={`批量顺序升级${isRelay ? "中转节点" : "执行机"}（${selectedRows.length} 台）`}
      onClose={onClose}
    >
      <ErrorNotice error={error} />
      <Notice tone={isRelay ? "orange" : ""}>
        系统将按下方顺序<strong>一次仅升级一台</strong>至{" "}
        <code>{targetVersion}</code>
        。任一台失败、取消或进入超时状态不明时，剩余队列立即暂停并等待人工处理。
        {isRelay
          ? ` 本批所选节点共涉及 ${totalAffectedRules} 条用户中转规则（含待退出和待切换，按规则去重）。`
          : ""}
      </Notice>
      <div className="mt16">
        {selectedRows.map((r, idx) => (
          <div key={r.id} className="between mt8">
            <span>
              {idx + 1}. <strong>{r.name}</strong>
              {isRelay && agentLinkedRoutes ? (
                <small className="muted">
                  {" "}
                  · 关联 {agentLinkedRoutes(r.id).length} 条隧道
                </small>
              ) : null}
            </span>
            <span className="mono">
              {r.version || "—"} → {targetVersion}
            </span>
          </div>
        ))}
      </div>
      {isRelay && (
        <div className="mt16">
          <Check
            checked={ackRestart}
            onChange={(e) => setAckRestart(e.target.checked)}
            label="已选择维护窗口，已知悉所选节点将逐台重启并短暂中断现有连接（约 2–5 秒/台）"
          />
        </div>
      )}
      <div className="form-actions mt16">
        <Button disabled={busy} onClick={onClose}>
          取消
        </Button>
        <Button
          primary
          disabled={busy || (isRelay && !ackRestart)}
          onClick={() => void submit()}
        >
          {busy ? "正在提交…" : "开始批量顺序升级"}
        </Button>
      </div>
    </Modal>
  );
}

export function ResolveUpgradeModal({
  kind,
  row,
  onClose,
  onSuccess,
}: {
  kind: "executors" | "agents";
  row: RecordData;
  onClose: () => void;
  onSuccess: (msg: string) => void;
}) {
  const role = kind === "agents" ? "relay" : "executor";
  const latest = row.latestUpgrade as AgentUpgradeRecord | undefined;
  const [note, setNote] = useState("");
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    if (busy || !confirmed) return;
    setBusy(true);
    setError("");
    try {
      const res = await post(
        `/api/admin/agent-upgrades/${role}/${encodeURIComponent(row.id)}/resolve`,
        {
          confirm: "RESOLVE_AGENT_UPGRADE_UNKNOWN",
          note: note.trim(),
        },
      );
      const nextState = res?.upgrade?.state;
      onSuccess(
        nextState === "succeeded"
          ? `已核实“${row.name}”运行目标版本并标记为升级成功。`
          : `已人工核实并解除“${row.name}”的未知升级阻塞。`,
      );
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      title={`核实解除升级阻塞：${row.name}`}
      onClose={onClose}
    >
      <ErrorNotice error={error} />
      <Notice tone="red">
        本次升级在安装或排空阶段超过时限未回报终态。为避免并发操作或状态漂移，系统当前持续阻断该节点的重复升级、新任务派发以及整站停站备份。请在对应
        VPS 上核查 <code>systemctl status</code> 与实际运行版本后再解除。
      </Notice>
      {latest && (
        <div className="mt16">
          <p>
            请求 ID：<code>{latest.requestId}</code> · 目标：
            <code>
              {latest.fromVersion || "—"} → {latest.targetVersion}
            </code>
          </p>
          <p className="muted mt8">
            最后更新时间：{date(latest.updatedAt || 0)}
            {latest.message ? ` · ${latest.message}` : ""}
          </p>
        </div>
      )}
      <div className="mt16">
        <Field
          label="核实备注（可选，记入审计与状态说明）"
          value={note}
          maxLength={200}
          onChange={(e) => setNote(e.target.value)}
          placeholder="例如：已 SSH 核实原版正常运行，未完成切换"
        />
      </div>
      <div className="mt16">
        <Check
          checked={confirmed}
          onChange={(e) => setConfirmed(e.target.checked)}
          label="我已在对应 VPS 上核实该 Agent 的运行状态与版本，确认解除未知阻塞"
        />
      </div>
      <div className="form-actions mt16">
        <Button disabled={busy} onClick={onClose}>
          取消
        </Button>
        <Button
          className="danger"
          disabled={busy || !confirmed}
          onClick={() => void submit()}
        >
          {busy ? "处理中…" : "确认解除阻塞"}
        </Button>
      </div>
    </Modal>
  );
}

export function ExecutorUpgradeHelpModal({
  row,
  agentBootstrapCommand,
  onClose,
  onError,
}: {
  row: RecordData;
  agentBootstrapCommand: string;
  onClose: () => void;
  onError: (msg: string) => void;
}) {
  const upgradeCmd = `${agentBootstrapCommand} --upgrade-in-place`;
  const diagnoseCmd = `${agentBootstrapCommand} --diagnose`;
  return (
    <Modal title={`执行机原地升级与诊断：${row.name}`} onClose={onClose}>
      <Notice>
        此执行机已部署。原地升级会保留原有执行机身份与控制面连接，无需重新生成安装令牌。首次经
        SSH 升级至 v2.20.0+ 并安装本机更新器后，后续版本可直接在面板点击「一键升级」。
      </Notice>
      <p className="mt16">
        在该执行机 VPS 的 root 终端运行以下原地升级命令（建议等在跑任务结束后执行；升级失败会自动回滚）：
      </p>
      <pre className="code-panel mt16">{upgradeCmd}</pre>
      <CopyButton
        text={upgradeCmd}
        label="复制原地升级命令"
        onError={onError}
      />
      <p className="mt16">只读检查执行机服务与健康检查状态（不重启服务）：</p>
      <pre className="code-panel mt16">{diagnoseCmd}</pre>
      <CopyButton
        text={diagnoseCmd}
        label="复制连接诊断命令"
        onError={onError}
      />
    </Modal>
  );
}
