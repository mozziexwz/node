import { useEffect, useRef, useState } from "react";
import { Plus } from "lucide-react";
import { api, post, array, download, copyText, RecordData } from "./api";
import { clearPageFilter, peekPageFilter, setPageFilter } from "./navigation";
import {
  relayAccountingVisible,
  relayNeedsRecovery,
  relaySegmentStopText,
  relayStatus,
} from "./relay-status";
import { RelayStatusDetail } from "./relay-status-view";
import { saveWithPreview, useImpactConfirm } from "./change-impact";
import { AdminRuleChange, RuleChangeBadges } from "./rule-change";
import { SiteSettings } from "./site-settings";
import { RelayCodeSettings } from "./relay-code";
import { LauncherSettings, settingsTabKey } from "./launcher";
import { NodeUpgradeSettings } from "./node-upgrade";
import {
  AgentBatchBanner,
  AgentUpgradeMeta,
  AgentUpgradeSettings,
  AgentVersionCell,
  BatchUpgradeModal,
  ExecutorUpgradeHelpModal,
  ResolveUpgradeModal,
  SingleUpgradeModal,
  isActiveUpgradeState,
} from "./agent-upgrade";
import { RelayProbeSettings } from "./probe";
import { GostDownloadPanel, GostMirrorSettings } from "./gost-mirrors";
import {
  AdminRuleVerify,
  RelayVerifySettings,
  VerifyBadge,
  matchesVerifyFilter,
  verifyFilterOptions,
} from "./relay-verify";
import {
  Header,
  Button,
  CopyButton,
  Field,
  Select,
  Check,
  Notice,
  Table,
  DragHandle,
  Modal,
  Badge,
  ConfirmModal,
  Empty,
  ErrorNotice,
  AsyncForm,
  useData,
  useVisibleInterval,
  leaves,
  date,
} from "./ui";

type Input = {
  key: string;
  label: string;
  type?: string;
  default?: any;
  options?: [string, string][];
  optional?: boolean;
  min?: number;
  step?: number | string;
  convert?: (s: any) => any;
};
type Resource = {
  title: string;
  sub?: string;
  url: string;
  key: string;
  fields: Input[];
  columns: [string, string][];
  method?: string;
  noDelete?: boolean;
};
function leafCents(value: unknown, minimum = 0): number {
  const count = Number(value);
  if (
    !Number.isSafeInteger(count) ||
    count < minimum ||
    count > Math.floor(Number.MAX_SAFE_INTEGER / 100)
  )
    throw new Error(`枫叶需为不小于 ${minimum} 的安全整数`);
  return count * 100;
}
const schemas: Record<string, Resource> = {
  plans: {
    title: "权益管理",
    url: "/api/admin/plans",
    key: "plans",
    fields: [
      { key: "name", label: "权益名称" },
      {
        key: "level",
        label: "权益等级",
        default: 1,
        options: [
          ["1", "L1"],
          ["2", "L2"],
          ["3", "L3"],
        ],
        convert: Number,
      },
      {
        key: "priceCents",
        label: "所需枫叶",
        type: "number",
        default: 0,
        min: 0,
        step: 1,
        convert: (v) => leafCents(v),
      },
      // Whole days only: the server stores plan days as an integer.
      { key: "days", label: "天数（1–31）", type: "number", default: 30, min: 1, step: 1 },
      {
        key: "trafficBytes",
        label: "流量（GB）",
        type: "number",
        default: 100,
        convert: (v) => Math.round(Number(v) * 1e9),
      },
      {
        key: "rateMbps",
        label: "每规则速率（Mbps）",
        type: "number",
        default: 1,
      },
      { key: "enabled", label: "上架", type: "checkbox", default: false },
      {
        key: "maxPurchasesPerUser",
        label: "每人限兑次数（0不限兑）",
        type: "number",
        default: 0,
        min: 0,
        step: 1,
      },
      {
        key: "currentHoldersOnly",
        label: "仅允许当前该权益有效用户兑换",
        type: "checkbox",
        default: false,
      },
      {
        key: "maxActiveHolders",
        label: "在持席位上限（0不限）",
        type: "number",
        default: 0,
        min: 0,
        step: 1,
      },
    ],
    // seatUsage is read-only and computed by the server; it is never a form
    // field, so a PUT cannot echo it back into a strict JSON decoder.
    columns: [
      ["name", "权益"],
      ["level", "等级"],
      ["priceCents", "所需枫叶"],
      ["days", "天数"],
      ["rateMbps", "每规则限速"],
      ["maxPurchasesPerUser", "每人限兑"],
      ["seatUsage", "在持 / 上限"],
      ["currentHoldersOnly", "仅当前持有人"],
      ["enabled", "已上架"],
    ],
  },
  payments: {
    title: "兑换渠道",
    url: "/api/admin/payment-channels",
    key: "channels",
    fields: [
      { key: "name", label: "渠道名称" },
      {
        key: "version",
        label: "协议版本",
        options: [
          ["v1", "易支付 v1 / MD5"],
          ["v2", "易支付 v2 / RSA"],
        ],
      },
      {
        key: "type",
        label: "支付类型",
        options: [
          ["wxpay", "微信"],
          ["alipay", "支付宝"],
        ],
      },
      { key: "gateway", label: "网关 HTTPS 地址", type: "url" },
      { key: "merchantId", label: "商户 ID" },
      {
        key: "merchantKey",
        label: "商户密钥",
        type: "password",
        optional: true,
      },
      {
        key: "privateKey",
        label: "商户 RSA 私钥",
        type: "textarea",
        optional: true,
      },
      {
        key: "platformPublicKey",
        label: "平台 RSA 公钥",
        type: "textarea",
        optional: true,
      },
      { key: "enabled", label: "启用", type: "checkbox", default: false },
    ],
    columns: [
      ["name", "渠道"],
      ["version", "版本"],
      ["type", "类型"],
      ["enabled", "启用"],
    ],
  },
  executors: {
    title: "控制执行机",
    sub: "固定排序，桌面端可拖动手柄调整顺序。",
    url: "/api/admin/executors",
    key: "executors",
    method: "PATCH",
    fields: [
      { key: "name", label: "执行机名称" },
      {
        key: "status",
        label: "状态",
        options: [
          ["active", "启用"],
          ["disabled", "停用（先完成现有任务）"],
          ["draining", "等待现有任务完成（不接新任务）"],
        ],
      },
      {
        key: "relayPushEnabled",
        label: "直连失败时经 SSH 推送 GOST（国内线路优质执行机按需开启）",
        type: "checkbox",
        default: false,
      },
      {
        key: "relayPriority",
        label: "自备中转任务优先级",
        default: "normal",
        options: [
          ["normal", "普通"],
          ["preferred", "优先（空闲时先领取中转任务）"],
        ],
      },
    ],
    columns: [
      ["name", "名称"],
      ["ip", "连接 IP"],
      ["status", "启用状态"],
      ["online", "在线状态"],
      ["relayPushEnabled", "SSH 推送"],
      ["relayPriority", "中转优先级"],
      ["slotUsage", "任务槽位（占用 / 总数）"],
      ["version", "程序版本"],
      ["lastSeenAt", "最后心跳"],
    ],
  },
  agents: {
    title: "节点",
    sub: "固定排序，桌面端可拖动手柄调整顺序。",
    url: "/api/admin/relay-agents",
    key: "agents",
    fields: [
      { key: "name", label: "名称" },
      { key: "address", label: "公网 IP" },
      {
        key: "addresses",
        label: "其他公网 IP（IPv4 / IPv6，每行一个；可留空）",
        type: "textarea",
        optional: true,
        convert: (v: string) =>
          v
            .split(/\r?\n/)
            .map((x) => x.trim())
            .filter(Boolean),
      },
      {
        key: "portRanges",
        label: "可用端口范围（多段用逗号分开）",
        default: "20000-59999",
        convert: (v: string) =>
          v.split(",").map((x) => {
            const [start, end] = x.trim().split("-").map(Number);
            return { start, end: end || start };
          }),
      },
      { key: "enabled", label: "启用", type: "checkbox", default: true },
    ],
    columns: [
      ["name", "名称"],
      ["address", "公网 IP"],
      ["online", "管理连接"],
      ["lifecycle", "节点状态"],
      ["version", "程序版本"],
      ["controlStatus", "管理认证 / 同步"],
      ["lastSeen", "最近真实同步"],
      ["enabled", "启用"],
    ],
  },
};
// "12 / 50（预占 2）" or "12 / 不限": holders against the configured limit,
// with granted pending reservations shown separately.
export function planSeatUsage(row: RecordData): string {
  const holders = Number(row.activeHolders || 0),
    reserved = Number(row.reservedSeats || 0),
    limit = Number(row.maxActiveHolders || 0);
  return `${holders} / ${limit > 0 ? limit : "不限"}${reserved > 0 ? `（预占 ${reserved}）` : ""}`;
}

// Lowering a finite limit below current occupancy moves the newest granted
// pending orders back to the waitlist; holders always keep their seats.
export function planLimitWarning(row: RecordData, next: number): string {
  const holders = Number(row.activeHolders || 0),
    reserved = Number(row.reservedSeats || 0);
  if (!row.id || !(next > 0) || next >= holders + reserved) return "";
  const moved = Math.min(reserved, holders + reserved - next);
  const parts: string[] = [];
  if (moved > 0) parts.push(`将有 ${moved} 张已获配的待付单转为等待空位`);
  if (next < holders) parts.push("现有持有人继续持有，新客暂停兑换");
  return parts.join("；");
}

function show(value: any, key: string, row: RecordData = {}) {
  if (key === "seatUsage") return planSeatUsage(row);
  if (key === "relayPriority") return value === "preferred" ? "优先" : "普通";
  if (key === "slotUsage")
    return `${Number(row.activeTasks || 0)} / ${Number(row.slots || 1)}`;
  if (key === "status")
    return (
      (
        {
          active: "启用",
          disabled: "停用",
          draining: "等待现有任务完成（不接新任务）",
        } as Record<string, string>
      )[String(value)] || String(value || "—")
    );
  if (key === "controlStatus")
    return (
      (
        {
          online: "已认证并同步",
          auth_error: "认证失败",
          recovery_required: "需要恢复连接",
        } as Record<string, string>
      )[String(value)] || "尚无成功同步报告"
    );
  if (key === "rateMbps") return `${value} Mbps`;
  if (key === "online")
    return (
      <Badge tone={value ? "green" : "orange"}>
        {value ? "在线" : "离线 / 未连接"}
      </Badge>
    );
  if (key === "priceCents") return `${leaves(value)}枫叶`;
  if (key === "level") return `L${value || 1}`;
  if (key === "maxPurchasesPerUser") return value ? `${value} 次` : "不限兑";
  if (key.endsWith("At") || key === "lastSeen") return date(value);
  if (typeof value === "boolean")
    return <Badge tone={value ? "green" : ""}>{value ? "是" : "否"}</Badge>;
  if (value == null || value === "") return "—";
  return String(value);
}
function associatedSegments(rule: RecordData): RecordData[] {
  return [
    ...(rule.segments || []),
    ...(rule.retiringSegments || []),
    ...(rule.migration?.pendingSegments || []),
  ];
}

export function ResourcePage({
  kind,
  onNavigate,
}: {
  kind: string;
  onNavigate?: (view: string) => void;
}) {
  const [showArchived, setShowArchived] = useState(false);
  const [agentQuery, setAgentQuery] = useState(() =>
    kind === "agents" ? peekPageFilter("agents")?.q || "" : "",
  );
  useEffect(() => {
    if (kind === "agents") clearPageFilter("agents");
  }, [kind]);
  const s = schemas[kind],
    { data, error, loading, reload } = useData(
      s.url + (kind === "agents" && showArchived ? "?includeArchived=1" : ""),
    );
  const { data: agentRoutesData } = useData(
    kind === "agents" ? "/api/admin/routes" : "",
  );
  const { data: agentRulesData } = useData(
    kind === "agents" ? "/api/admin/user-rules" : "",
  );
  const agentRoutes = array(agentRoutesData, "routes");
  const agentRules = array(agentRulesData, "rules");
  function agentLinkedRoutes(agentID: string) {
    return agentRoutes.filter((r) => {
      const ids = [
        r.entryAgentId,
        ...(r.hops || []).flatMap((h: RecordData) => h.agentIds || []),
        ...(r.exit?.agentIds || []),
      ];
      return ids.includes(agentID);
    });
  }
  function agentRuleCount(ids: string[], activeOnly = false) {
    const selected = new Set(ids);
    return agentRules.filter((r) =>
      (activeOnly ? r.segments || [] : associatedSegments(r)).some(
        (seg: RecordData) => selected.has(seg.agentId),
      ),
    ).length;
  }
  const [askImpact, impactDialog] = useImpactConfirm("确认节点变更影响");
  const [editing, setEditing] = useState<RecordData | null>(null),
    [values, setValues] = useState<RecordData>({}),
    [message, setMessage] = useState(""),
    [success, setSuccess] = useState(""),
    [token, setToken] = useState<RecordData | null>(null),
    [blockedAgent, setBlockedAgent] = useState<RecordData | null>(null),
    [deletedAgent, setDeletedAgent] = useState<RecordData | null>(null),
    [cleanupHelp, setCleanupHelp] = useState(false),
    [upgradeExecutorHelp, setUpgradeExecutorHelp] = useState<RecordData | null>(
      null,
    ),
    [singleUpgradeRow, setSingleUpgradeRow] = useState<RecordData | null>(null),
    [resolveUpgradeRow, setResolveUpgradeRow] = useState<RecordData | null>(
      null,
    ),
    [confirmCancelRow, setConfirmCancelRow] = useState<RecordData | null>(null),
    [confirmCancelBatchId, setConfirmCancelBatchId] = useState(""),
    [selectedUpgradeIds, setSelectedUpgradeIds] = useState<string[]>([]),
    [batchUpgradeOpen, setBatchUpgradeOpen] = useState(false),
    [upgradeActionBusy, setUpgradeActionBusy] = useState(false),
    [orderedIds, setOrderedIds] = useState<string[] | null>(null),
    [reordering, setReordering] = useState(false);
  const agentBootstrapCommand = `curl -fsSL --proto '=https' --tlsv1.2 https://raw.githubusercontent.com/mozziexwz/node/v2.23.1/agent.sh -o /tmp/msboost-agent-install.sh && bash /tmp/msboost-agent-install.sh --capability ${kind === "executors" ? "executor" : "relay"} --server '${location.origin}'${kind === "executors" ? "" : " --offline-policy keep_last"}`;
  const relayFreshResetCommand = `${agentBootstrapCommand} --fresh-reset --acknowledge-relay-restart`;
  const cleanupRole = kind === "executors" ? "executor" : "relay";
  const cleanupCommand = `curl -fsSL --proto '=https' --tlsv1.2 https://raw.githubusercontent.com/mozziexwz/node/v2.23.1/deploy/cleanup-agent.sh -o /tmp/msboost-cleanup-agent.sh && bash /tmp/msboost-cleanup-agent.sh --capability ${cleanupRole} --check`;
  const relayUninstallCommand = (id: string) =>
    `curl -fsSL --proto '=https' --tlsv1.2 https://raw.githubusercontent.com/mozziexwz/node/v2.23.1/deploy/uninstall-agent.sh -o /tmp/msboost-relay-uninstall.sh && bash /tmp/msboost-relay-uninstall.sh --agent-id '${id}' --server '${location.origin}' --acknowledge-stop`;
  async function freshResetAgent(row: RecordData) {
    if (
      !confirm(
        `全新重装“${row.name}”？仅在旧中转全部已明确停止、没有关联线路/用户中转时才会通过。成功后旧节点 ID 和管理凭据永久失效，并生成新 ID；原 VPS 的服务须在维护窗口使用新令牌重装，现有连接可能中断。`,
      )
    )
      return;
    try {
      setMessage("");
      const response = await post(`${s.url}/${row.id}/fresh-reset`, {
        confirm: "INTERRUPT_AND_REPLACE_RELAY",
      });
      setBlockedAgent(null);
      setToken({ ...response, reinstall: true, freshReset: true });
      reload();
    } catch (e) {
      setMessage((e as Error).message);
    }
  }
  function open(row: RecordData = {}) {
    const initial: RecordData = {};
    for (const f of s.fields) {
      let v = row[f.key] ?? f.default ?? f.options?.[0][0] ?? "";
      if (
        f.type === "password" ||
        f.key === "privateKey" ||
        f.key === "platformPublicKey"
      )
        v = "";
      if (kind === "executors" && f.key === "relayPriority" && !v)
        v = "normal";
      if (kind === "plans" && row.id) {
        if (f.key === "priceCents") v = Math.trunc(row.priceCents / 100);
        if (f.key === "trafficBytes") v = row.trafficBytes / 1e9;
      }
      if (f.key === "portRanges" && Array.isArray(v))
        v = v.map((p: RecordData) => `${p.start}-${p.end}`).join(",");
      if (f.key === "addresses" && Array.isArray(v)) v = v.join("\n");
      initial[f.key] = v;
    }
    setValues(initial);
    setEditing(row);
  }
  const rawRows = array(data, s.key);
  useEffect(() => {
    setOrderedIds(null);
  }, [data, kind, showArchived]);
  const orderedRawRows = orderedIds
    ? [
        ...orderedIds
          .map((id) => rawRows.find((r) => String(r.id) === id))
          .filter((r): r is RecordData => Boolean(r)),
        ...rawRows.filter((r) => !orderedIds.includes(String(r.id))),
      ]
    : rawRows;
  const rows =
    kind === "agents" && agentQuery.trim()
      ? orderedRawRows.filter((row) =>
          `${row.name} ${row.id} ${row.address}`
            .toLowerCase()
            .includes(agentQuery.trim().toLowerCase()),
        )
      : orderedRawRows;
  const isAgentKind = kind === "executors" || kind === "agents";
  const canReorder =
    isAgentKind && !(kind === "agents" && agentQuery.trim() !== "");
  async function handleReorder(fromIndex: number, toIndex: number) {
    if (!canReorder || reordering || fromIndex === toIndex) return;
    const next = rows.slice();
    const [moved] = next.splice(fromIndex, 1);
    next.splice(toIndex, 0, moved);
    const ids = next.map((r) => String(r.id));
    setOrderedIds(ids);
    setReordering(true);
    setMessage("");
    try {
      await post(`${s.url}/order`, { ids }, "PUT");
      reload();
    } catch (e) {
      setOrderedIds(null);
      setMessage((e as Error).message);
    } finally {
      setReordering(false);
    }
  }
  const upgradeMeta = isAgentKind
    ? (data?.agentUpgrade as AgentUpgradeMeta | undefined)
    : undefined;
  const upgradeTargetVersion =
    upgradeMeta?.targetVersion || upgradeMeta?.panelVersion || "";
  const showBatchSelect =
    isAgentKind &&
    !!upgradeMeta?.settings?.batchEnabled &&
    !!upgradeMeta?.panelEligible;
  const eligibleUpgradeIds = showBatchSelect
    ? rows.filter((r) => r.upgradeAvailable).map((r) => String(r.id))
    : [];
  const eligibleUpgradeIdsKey = eligibleUpgradeIds.join(",");
  useEffect(() => {
    if (!showBatchSelect) {
      setSelectedUpgradeIds((cur) => (cur.length ? [] : cur));
      return;
    }
    const allowed = new Set(
      eligibleUpgradeIdsKey ? eligibleUpgradeIdsKey.split(",") : [],
    );
    setSelectedUpgradeIds((cur) => {
      const kept = cur.filter((id) => allowed.has(id));
      return kept.length === cur.length ? cur : kept;
    });
  }, [showBatchSelect, eligibleUpgradeIdsKey]);
  const liveBatches = (upgradeMeta?.activeBatches ??
    (upgradeMeta?.activeBatch ? [upgradeMeta.activeBatch] : [])
  ).filter((batch) => ["running", "paused"].includes(batch.status));
  const hasActiveUpgrade =
    isAgentKind &&
    (rawRows.some((r) => isActiveUpgradeState(r.latestUpgrade?.state)) ||
      liveBatches.some((batch) => batch.status === "running"));
  useVisibleInterval(
    reload,
    isAgentKind && !reordering ? (hasActiveUpgrade ? 4000 : 10000) : null,
  );
  async function confirmCancelUpgrade() {
    if (!confirmCancelRow || upgradeActionBusy) return;
    const role = kind === "agents" ? "relay" : "executor";
    setUpgradeActionBusy(true);
    setMessage("");
    setSuccess("");
    try {
      await post(
        `/api/admin/agent-upgrades/${role}/${encodeURIComponent(confirmCancelRow.id)}/cancel`,
        {},
      );
      setSuccess(`已取消“${confirmCancelRow.name}”的升级任务。`);
      setConfirmCancelRow(null);
      reload();
    } catch (e) {
      setMessage((e as Error).message);
      setConfirmCancelRow(null);
      reload();
    } finally {
      setUpgradeActionBusy(false);
    }
  }
  async function resumeUpgradeBatch(batchId: string, confirmCompletedAgentId?: string) {
    if (upgradeActionBusy) return;
    setUpgradeActionBusy(true);
    setMessage("");
    setSuccess("");
    try {
      const result = await post(
        `/api/admin/agent-upgrades/batches/${encodeURIComponent(batchId)}/resume`,
        { confirmCompletedAgentId },
      );
      if (result.batch?.status === "paused") {
        setMessage("已记录人工核实，下一节点仍需处理，批次已暂停。");
      } else {
        setSuccess(result.batch?.status === "completed" ? "批量顺序升级已完成。" : "已继续批量顺序升级剩余队列。");
      }
      reload();
    } catch (e) {
      setMessage((e as Error).message);
    } finally {
      setUpgradeActionBusy(false);
    }
  }
  async function confirmCancelBatch() {
    if (!confirmCancelBatchId || upgradeActionBusy) return;
    setUpgradeActionBusy(true);
    setMessage("");
    setSuccess("");
    try {
      await post(
        `/api/admin/agent-upgrades/batches/${encodeURIComponent(confirmCancelBatchId)}/cancel`,
        {},
      );
      setSuccess("已取消批量升级剩余队列。");
      setConfirmCancelBatchId("");
      reload();
    } catch (e) {
      setMessage((e as Error).message);
      setConfirmCancelBatchId("");
    } finally {
      setUpgradeActionBusy(false);
    }
  }
  const allEligibleSelected =
    eligibleUpgradeIds.length > 0 &&
    eligibleUpgradeIds.every((id) => selectedUpgradeIds.includes(id));
  const selectedUpgradeRows = rows.filter((r) =>
    selectedUpgradeIds.includes(String(r.id)),
  );
  return (
    <>
      <Header title={s.title} sub={s.sub}>
        {isAgentKind && (
          <Button onClick={() => setCleanupHelp(true)}>本机清理说明</Button>
        )}
        {showBatchSelect && (
          <Button
            className="soft"
            disabled={
              selectedUpgradeIds.length === 0 ||
              liveBatches.length > 0
            }
            onClick={() => setBatchUpgradeOpen(true)}
          >
            批量顺序升级
            {selectedUpgradeIds.length > 0
              ? `（${selectedUpgradeIds.length}）`
              : ""}
          </Button>
        )}
        <Button primary onClick={() => open()}>
          <Plus size={16} />
          新增
        </Button>
      </Header>
      <ErrorNotice error={error || message} />
      {isAgentKind && liveBatches.length > 1 && (
        <Notice tone="orange">同角色存在多个未结束批次，请先核对并取消多余批次。</Notice>
      )}
      {isAgentKind && liveBatches.map((batch) => (
        <AgentBatchBanner
          key={batch.id + ":" + batch.updatedAt}
          batch={batch}
          multiple={liveBatches.length > 1}
          rows={rawRows}
          busy={upgradeActionBusy}
          onResume={(id, completed) => void resumeUpgradeBatch(id, completed)}
          onCancel={(id) => setConfirmCancelBatchId(id)}
        />
      ))}
      {kind === "agents" && (
        <div className="filterbar mt16">
          <input
            type="search"
            aria-label="搜索节点"
            placeholder="搜索节点名称 / IP / ID…"
            value={agentQuery}
            onChange={(e) => setAgentQuery(e.target.value)}
          />
          <Check
            checked={showArchived}
            onChange={(e) => setShowArchived(e.target.checked)}
            label="显示已封存节点（仍保留端口和业务记录）"
          />
        </div>
      )}
      {success && <Notice>{success}</Notice>}
      {kind === "plans" && (
        <Notice>
          L3 权益可使用 L1、L2、L3 线路，L2 可使用 L1、L2 线路，L1 仅可使用 L1
          线路。每人限兑次数填写 0
          表示不限兑；“仅允许当前该权益有效用户兑换”用于暂停接纳新用户，但保留当前有效持有人的续兑。重置限兑计数只影响该权益之后的限兑判断，不撤销历史订单或已生效权益。
          在持席位上限含有效持有人和已获配的待付订单。降额优先保留在持用户，待付订单按建单先后取得剩余名额；“在持
          / 上限”列只读，不随表单提交，明确填写 0 才解除上限。
        </Notice>
      )}
      {kind === "agents" && message && (
        <div className="actions mt16">
          <a className="btn" href="#routes">
            管理关联隧道
          </a>
          <a className="btn" href="#rules">
            管理用户中转
          </a>
        </div>
      )}
      {kind === "payments" && (
        <Notice>
          通知地址（异步回调）和返回地址（同步跳转）由本站 PUBLIC_URL 自动生成，
          每次兑换自动提交，无需手填。保存渠道后点击“编辑”查看并复制。
          通知地址须公网 HTTPS
          可达；若支付商户后台要求域名或通知白名单，请填写对应地址。
          同步返回仅查询兑换记录，不作为付款凭据。保存后的密钥不回显。
        </Notice>
      )}
      <div className="card flush mt16">
        <Table
          loading={loading}
          error={error}
          rowKeys={rows.map((row) => String(row.id))}
          onReorder={
            isAgentKind
              ? (from, to) => void handleReorder(from, to)
              : undefined
          }
          dragDisabled={!canReorder || reordering}
          headers={[
            ...(showBatchSelect
              ? [
                  <input
                    key="select-all-upgrade"
                    type="checkbox"
                    aria-label="全选可升级项"
                    disabled={eligibleUpgradeIds.length === 0}
                    checked={allEligibleSelected}
                    onChange={(e) =>
                      setSelectedUpgradeIds(
                        e.target.checked ? eligibleUpgradeIds : [],
                      )
                    }
                  />,
                ]
              : []),
            ...s.columns.map((c) => c[1]),
            ...(kind === "agents" ? ["关联隧道 / 影响规则"] : []),
            "操作",
          ]}
          labels={
            showBatchSelect
              ? [
                  "选择",
                  ...s.columns.map((c) => c[1]),
                  ...(kind === "agents" ? ["关联隧道 / 影响规则"] : []),
                  "操作",
                ]
              : undefined
          }
          rows={rows.map((row) => {
            const linkedRoutes =
              kind === "agents" ? agentLinkedRoutes(row.id) : [];
            const affectedRules =
              kind === "agents" ? agentRuleCount([row.id]) : 0;
            const rowId = String(row.id);
            const checked = selectedUpgradeIds.includes(rowId);
            return [
              ...(showBatchSelect
                ? [
                    <input
                      key={`sel-${rowId}`}
                      type="checkbox"
                      aria-label={`选择升级 ${row.name}`}
                      disabled={!row.upgradeAvailable}
                      checked={checked}
                      onChange={(e) =>
                        setSelectedUpgradeIds((cur) =>
                          e.target.checked
                            ? cur.includes(rowId)
                              ? cur
                              : [...cur, rowId]
                            : cur.filter((id) => id !== rowId),
                        )
                      }
                    />,
                  ]
                : []),
              ...s.columns.map(([key]) =>
                isAgentKind && key === "name" ? (
                  <span className="drag-name">
                    <DragHandle
                      disabled={!canReorder || reordering || rows.length < 2}
                    />
                    <span>{show(row[key], key, row)}</span>
                  </span>
                ) : kind === "agents" && key === "lifecycle" ? (
                  <div>
                    <div>{show(row[key], key, row)}</div>
                    {row.accountingDegraded && (
                      <div className="mt8">
                        <Badge tone="red">计量降级</Badge>
                        <small className="muted">
                          先停止 / 撤销该节点全部规则 → 降级退役或全新重装
                        </small>
                      </div>
                    )}
                  </div>
                ) : isAgentKind && key === "version" ? (
                  <AgentVersionCell
                    row={row}
                    upgradeMeta={upgradeMeta}
                    onCancel={(r) => setConfirmCancelRow(r)}
                    onResolve={(r) => setResolveUpgradeRow(r)}
                  />
                ) : (
                  show(row[key], key, row)
                ),
              ),
              ...(kind === "agents"
                ? [
                    <div>
                      <div className="actions">
                        {linkedRoutes.length ? (
                          linkedRoutes.map((rt) => (
                            <Button
                              key={rt.id}
                              className="small soft"
                              onClick={() => {
                                setPageFilter("routes", { q: rt.name });
                                if (onNavigate) onNavigate("routes");
                                else location.hash = "routes";
                              }}
                            >
                              {rt.name}
                            </Button>
                          ))
                        ) : (
                          <span className="muted">无关联隧道</span>
                        )}
                      </div>
                      <div className="mt8">
                        <Button
                          className="small"
                          disabled={affectedRules === 0}
                          onClick={() => {
                            setPageFilter("rules", {
                              agentId: row.id,
                              agentName: row.name,
                            });
                            if (onNavigate) onNavigate("rules");
                            else location.hash = "rules";
                          }}
                        >
                          受影响规则：{affectedRules} 条（含现役 {agentRuleCount([row.id], true)} 条）
                        </Button>
                      </div>
                    </div>,
                  ]
                : []),
              <div className="actions">
              {isAgentKind && row.upgradeAvailable && (
                <Button primary onClick={() => setSingleUpgradeRow(row)}>
                  一键升级
                </Button>
              )}
              <Button disabled={!!row.archived} onClick={() => open(row)}>
                编辑
              </Button>
              {kind === "agents" && (
                <Button
                  onClick={async () => {
                    if (
                      !confirm(
                        row.archived
                          ? "恢复显示此节点？不会自动恢复管理凭据或启用中转。"
                          : `封存“${row.name}”？管理凭据将失效，关联隧道停止接纳新配置。远端中转可能继续，端口和历史仍保留；这不是停止或删除。`,
                      )
                    )
                      return;
                    try {
                      const result = await post(`${s.url}/${row.id}/archive`, {
                        archived: !row.archived,
                        confirm: "KEEP_REMOTE_STATE_AND_RESERVATIONS",
                      });
                      setSuccess(result.message);
                      setMessage("");
                      reload();
                    } catch (e) {
                      setMessage((e as Error).message);
                    }
                  }}
                >
                  {row.archived ? "恢复显示" : "封存"}
                </Button>
              )}
              {kind === "plans" && (
                <Button
                  onClick={async () => {
                    if (
                      !confirm(
                        `重置“${row.name}”所有用户的限兑计数？该操作不会撤销历史订单或已生效权益，但不能恢复原计数。`,
                      )
                    )
                      return;
                    try {
                      setMessage("");
                      setSuccess("");
                      await post(
                        `${s.url}/${row.id}/reset-redemption-count`,
                        {},
                      );
                      setSuccess(`已重置“${row.name}”所有用户的限兑计数。`);
                      reload();
                    } catch (e) {
                      setMessage((e as Error).message);
                    }
                  }}
                >
                  重置限兑计数
                </Button>
              )}
              {(kind === "executors" ||
                (kind === "agents" && row.enrollmentAllowed === true)) && (
                <Button
                  onClick={async () => {
                    if (
                      !confirm(
                        kind === "executors"
                          ? "生成新的安装令牌？旧令牌将立即失效，已有执行机需要重新安装。"
                          : "为待安装节点生成新的安装令牌？上一次未使用的令牌会失效。请只在对应 VPS 上安装；已有业务请先检查连接，不要重复安装。",
                      )
                    )
                      return;
                    try {
                      setToken({
                        ...(await post(`${s.url}/${row.id}/enrollment`, {})),
                        reinstall: true,
                      });
                      reload();
                    } catch (e) {
                      setMessage((e as Error).message);
                    }
                  }}
                >
                  部署 / 重装
                </Button>
              )}
              {kind === "executors" && (
                <Button onClick={() => setUpgradeExecutorHelp(row)}>
                  SSH 原地升级
                </Button>
              )}
              {kind === "executors" && (
                <Button
                  onClick={async () => {
                    if (
                      !confirm(
                        "紧急撤销会使结果回传失效，但不会停止 VPS 上的命令。未结束任务将保留占用，需在 VPS 控制台核实结束后解除。确认继续？",
                      )
                    )
                      return;
                    try {
                      await post(`${s.url}/${row.id}/revoke`, {
                        confirm: "REVOKE_EXECUTOR",
                      });
                      reload();
                    } catch (e) {
                      setMessage((e as Error).message);
                    }
                  }}
                >
                  紧急撤销
                </Button>
              )}
              {kind === "agents" &&
                !row.archived &&
                row.enrollmentAllowed !== true && (
                  <>
                    <Button onClick={() => setBlockedAgent(row)}>
                      {row.reconcileState === "recovery_required"
                        ? "恢复管理连接"
                        : "升级 / 检查连接"}
                    </Button>
                  </>
                )}
              {!s.noDelete && (
                <Button
                  onClick={async () => {
                    if (
                      !confirm(
                        kind === "agents"
                          ? row.canCancelRegistration
                            ? `取消“${row.name}”这次失败注册？系统会重新核对没有下发业务，再使此身份失效；不会清空 VPS。`
                            : `删除节点“${row.name}”？有关联业务或尚未确认停止时，需要先处理关联配置。删除管理记录不会自动卸载 VPS 上的程序。`
                          : `删除“${row.name || row.email}”？有关联业务的记录会被保护。`,
                      )
                    )
                      return;
                    try {
                      await api(s.url + "/" + row.id, { method: "DELETE" });
                      if (kind === "agents") setDeletedAgent(row);
                      reload();
                    } catch (e) {
                      setMessage((e as Error).message);
                    }
                  }}
                >
                  {kind === "agents" && row.canCancelRegistration
                    ? "取消失败注册"
                    : "删除"}
                </Button>
              )}
            </div>,
            ];
          })}
        />
      </div>
      {kind === "executors" && <GostDownloadPanel executors={rows} />}
      {cleanupHelp && (
        <Modal
          title={
            cleanupRole === "executor" ? "卸载本机执行机" : "清理残缺的节点安装"
          }
          onClose={() => setCleanupHelp(false)}
        >
          <p>
            在需要清理的 VPS 上用 root
            运行下列命令，先查看本机组件清单。它会识别本项目安装的文件，也支持身份文件缺失或损坏的安装。
          </p>
          <pre className="code-panel mt16">{cleanupCommand}</pre>
          <CopyButton
            text={cleanupCommand}
            label="复制扫描命令"
            onError={setMessage}
          />
          <p className="mt16">确认清单后运行：</p>
          <pre className="code-panel">{`bash /tmp/msboost-cleanup-agent.sh --capability ${cleanupRole} --cleanup`}</pre>
          <p className="mt16">
            终端会要求确认角色及本机主机名。清理会停止此角色的连接，保留私有备份、共享程序及同机另一个角色。执行机请先停止接新任务并等待现有任务结束；直接清理可能丢失尚未回传的结果。
          </p>
          <p className="muted mt16">
            本机清理不自动删除面板记录。路径归属不明或进程无法停止时会保留文件并说明原因。
          </p>
        </Modal>
      )}
      {editing && (
        <Modal
          title={(editing.id ? "编辑" : "新增") + s.title}
          onClose={() => setEditing(null)}
        >
          {kind === "payments" && editing.id && (
            <section aria-label="支付通知与返回地址">
              <Field
                label="通知地址 / 异步回调地址（自动生成）"
                value={editing.notifyUrl || ""}
                readOnly
              />
              <Button
                onClick={() =>
                  void copyText(editing.notifyUrl || "").catch((e) =>
                    setMessage(e.message),
                  )
                }
              >
                复制通知地址
              </Button>
              <div className="mt16">
                <Field
                  label="返回地址 / 同步跳转入口（模板）"
                  value={editing.returnUrlTemplate || ""}
                  readOnly
                />
                <Button
                  onClick={() =>
                    void copyText(editing.returnUrlTemplate || "").catch((e) =>
                      setMessage(e.message),
                    )
                  }
                >
                  复制返回地址模板
                </Button>
              </div>
              <p className="muted mt16">
                这是本站自动生成的地址，不是支付网关地址。每笔兑换会把{" "}
                {"{orderId}"}{" "}
                替换为实际兑换编号；模板不能直接作为测试付款链接。兑换结果仅以异步验签后的服务端记录为准。
              </p>
            </section>
          )}
          <AsyncForm
            onSubmit={async () => {
              let body: RecordData = {};
              for (const f of s.fields) {
                if (
                  kind === "payments" &&
                  (values.version === "v1"
                    ? ["privateKey", "platformPublicKey"].includes(f.key)
                    : f.key === "merchantKey")
                )
                  continue;
                // Creating an executor takes only its name.
                if (
                  kind === "executors" &&
                  !editing.id &&
                  ["status", "relayPushEnabled", "relayPriority"].includes(f.key)
                )
                  continue;
                const val = values[f.key];
                if (f.optional && !val) continue;
                body[f.key] = f.convert
                  ? f.convert(val)
                  : f.type === "number"
                    ? Number(val)
                    : val;
              }
              if (kind === "plans") {
                const warning = planLimitWarning(
                  editing,
                  Number(body.maxActiveHolders),
                );
                if (warning && !confirm(`${warning}。确认保存新的席位上限？`))
                  throw new Error("已取消保存，席位上限未修改");
              }
              // A node edit re-plans the rules on it: preview, then save
              // bound to that preview.
              const response =
                kind === "agents" && editing.id
                  ? await saveWithPreview(
                      `${s.url}/${editing.id}/preview-save`,
                      `${s.url}/${editing.id}`,
                      {
                        ...body,
                        forceSingleStepReplace: !!values.forceSingleStepReplace,
                      },
                      askImpact,
                    )
                  : await post(
                      s.url + (editing.id ? "/" + editing.id : ""),
                      body,
                      editing.id ? s.method || "PUT" : "POST",
                    );
              if (response.token || response.enrollmentToken)
                setToken(response);
              setEditing(null);
              reload();
            }}
          >
            <div className="form-grid">
              {s.fields
                .filter(
                  (f) =>
                    !(
                      kind === "payments" &&
                      (values.version === "v1"
                        ? ["privateKey", "platformPublicKey"].includes(f.key)
                        : f.key === "merchantKey")
                    ) &&
                    !(
                      kind === "executors" &&
                      !editing.id &&
                      ["status", "relayPushEnabled", "relayPriority"].includes(
                        f.key,
                      )
                    ),
                )
                .map((f) =>
                  f.type === "checkbox" ? (
                    <Check
                      key={f.key}
                      checked={!!values[f.key]}
                      onChange={(e) =>
                        setValues({ ...values, [f.key]: e.target.checked })
                      }
                      label={f.label}
                    />
                  ) : f.options ? (
                    <Select
                      key={f.key}
                      label={f.label}
                      value={values[f.key]}
                      onChange={(e) =>
                        setValues({ ...values, [f.key]: e.target.value })
                      }
                    >
                      {f.options.map(([v, n]) => (
                        <option key={v} value={v}>
                          {n}
                        </option>
                      ))}
                    </Select>
                  ) : f.type === "textarea" ? (
                    <label className="field full" key={f.key}>
                      <span>{f.label}</span>
                      <textarea
                        value={values[f.key]}
                        onChange={(e) =>
                          setValues({ ...values, [f.key]: e.target.value })
                        }
                        rows={5}
                      />
                    </label>
                  ) : (
                    <Field
                      key={f.key}
                      label={f.label}
                      type={f.type || "text"}
                      value={values[f.key]}
                      onChange={(e) =>
                        setValues({ ...values, [f.key]: e.target.value })
                      }
                      required={!f.optional}
                      min={f.min}
                      autoComplete={
                        f.type === "password" ? "new-password" : undefined
                      }
                      step={f.type === "number" ? (f.step ?? "any") : undefined}
                    />
                  ),
                )}
            </div>
            {kind === "agents" && editing.id && (
              <>
                <Check
                  className="mt16"
                  checked={!!values.forceSingleStepReplace}
                  onChange={(e) =>
                    setValues({
                      ...values,
                      forceSingleStepReplace: e.target.checked,
                    })
                  }
                  label="强制单步替换地址（节点是隧道上一跳时，默认要求先追加新 IP、再删除旧 IP；单步替换在节点出站地址切换前会中断）"
                />
                <p className="muted mt8">
                  保存前会预览对运行中规则的影响：增删公网 IP、端口范围等变更会原地重新规划此节点上的规则，确认后在线生效。
                </p>
              </>
            )}
          </AsyncForm>
        </Modal>
      )}
      {impactDialog}
      {blockedAgent && kind === "agents" && (
        <Modal
          title={`节点维护：${blockedAgent.name}`}
          onClose={() => setBlockedAgent(null)}
        >
          <ErrorNotice error={message} />
          {blockedAgent.actionHint && (
            <Notice>{blockedAgent.actionHint}</Notice>
          )}
          {blockedAgent.canCancelRegistration ? (
            <>
              <Button
                onClick={async () => {
                  if (!confirm("确认取消这次未完成的注册？不会清空 VPS。"))
                    return;
                  try {
                    await api(`${s.url}/${blockedAgent.id}`, {
                      method: "DELETE",
                    });
                    setBlockedAgent(null);
                    reload();
                  } catch (e) {
                    setMessage((e as Error).message);
                  }
                }}
              >
                取消失败注册
              </Button>
            </>
          ) : blockedAgent.reconcileState === "recovery_required" ? (
            <>
              <Notice>
                网站恢复后需要重新连接这个节点。请在面板服务器运行下面命令，向导会核对节点并自动传送恢复材料，无需编辑文件。
              </Notice>
              <pre className="code-panel mt16">msboost relay-reconnect</pre>
              <p>
                按提示选择节点、输入节点 SSH
                信息，并确认旧面板已停用。配置一致的中转可保留；有差异时向导会列出影响，再由你选择处理。
              </p>
            </>
          ) : (
            <>
              <Notice>
                此节点已经安装。日常升级会保留原身份和配置，不需要新的安装令牌。
              </Notice>
              <p className="mt16">
                在此节点 VPS 的 root
                终端运行下方命令升级。服务会重启，现有连接可能短暂中断，请选择维护时间。
              </p>
              <pre className="code-panel mt16">{`${agentBootstrapCommand} --upgrade-in-place --acknowledge-relay-restart`}</pre>
              <Button
                onClick={() =>
                  void copyText(
                    `${agentBootstrapCommand} --upgrade-in-place --acknowledge-relay-restart`,
                  ).catch((e) => setMessage(e.message))
                }
              >
                复制保留配置的升级命令
              </Button>
              <p className="mt16">检查管理连接（不重启服务）：</p>
              <pre className="code-panel">{`${agentBootstrapCommand} --diagnose`}</pre>
              <Button
                onClick={() =>
                  void copyText(`${agentBootstrapCommand} --diagnose`).catch(
                    (e) => setMessage(e.message),
                  )
                }
              >
                复制检查命令
              </Button>
            </>
          )}
          <p className="mt16">
            需要清除原配置重新部署时，先在下方处理关联线路和用户中转，再申请重新部署。
          </p>
          <p className="muted mt16">
            重新部署会中断此节点现有连接。管理连接离线时，节点仍可能继续中转。
          </p>
          <p className="mt16">
            确定不再使用本机节点？在该节点 VPS 的 root 终端运行以下卸载命令。
            无需等待面板在线或中转停止确认，会中断全部现有连接并保留私有备份。
            卸载不会自动删除后台记录或释放预留端口，请另行处理关联业务。
          </p>
          <pre className="code-panel">
            {relayUninstallCommand(blockedAgent.id)}
          </pre>
          <Button
            onClick={() =>
              void copyText(relayUninstallCommand(blockedAgent.id)).catch((e) =>
                setMessage(e.message),
              )
            }
          >
            复制本机节点卸载命令
          </Button>
          <div className="actions mt16">
            <Button
              primary
              disabled={blockedAgent.reconcileState === "recovery_required"}
              onClick={() => void freshResetAgent(blockedAgent)}
            >
              申请重新部署
            </Button>
            <a className="btn" href="#routes">
              管理关联隧道
            </a>
            <a className="btn" href="#rules">
              管理用户中转
            </a>
            <a
              className="btn"
              href="https://github.com/mozziexwz/node/blob/v2.23.1/docs/relay-recovery.md"
              target="_blank"
              rel="noopener noreferrer"
            >
              节点维护帮助
            </a>
          </div>
        </Modal>
      )}
      {deletedAgent && kind === "agents" && (
        <Modal title="节点已从控制面退役" onClose={() => setDeletedAgent(null)}>
          <Notice tone="orange">
            已撤销“{deletedAgent.name}”的旧管理身份；这不等于原 VPS
            上的进程已停止。 请在确认旧业务可中断后，到该节点 VPS 的 root
            终端运行下方命令。 命令只接受与此节点
            ID、控制面地址及本项目受管标记一致的安装；不删除其他服务。
          </Notice>
          <pre className="code-panel mt16">
            {relayUninstallCommand(deletedAgent.id)}
          </pre>
          <CopyButton
            onCopy={() => copyText(relayUninstallCommand(deletedAgent.id))}
            label="复制本机 Agent 清理命令"
            onError={setMessage}
          />
          <p className="muted mt16">
            需要重新使用这台 VPS
            时，先完成清理，再新增节点并使用新节点令牌安装。
            无需等待面板在线或中转终态。脚本会先停止整个节点服务，再备份清理；
            仅目标身份不符、文件归属不明或进程无法停止时会中止，避免误删。
            旧备份和同机执行机保留；本次卸载备份路径会在终端显示。
          </p>
        </Modal>
      )}
      {token && (
        <Modal
          title="一键部署（令牌仅显示一次）"
          onClose={() => setToken(null)}
        >
          <Notice tone="orange">
            在目标 Debian VPS 的 root
            终端运行下面命令，再粘贴令牌。令牌不会进入命令行历史；不要发给客户。节点注册令牌有有效期，过期可重新生成。
          </Notice>
          {kind === "agents" && (
            <Notice tone="orange">
              {token.freshReset
                ? `旧节点 ${token.oldAgentId} 已退役，原管理凭据失效；新节点 ${token.agent?.id} 已创建。请在 15 分钟内于原 VPS 完成全新重装。`
                : token.reinstall
                  ? "已生成新的节点注册令牌。"
                  : "若目标 VPS 曾安装中转 Agent，"}
              已安装节点的日常更新请返回列表使用“升级 /
              检查连接”。只有明确要清除原节点配置时才使用全新重装；网站灾难恢复后使用“恢复管理连接”。
            </Notice>
          )}
          {!token.freshReset && (
            <>
              <p className="mt16">
                {kind === "agents" ? "首次部署到空白 VPS：" : "安装执行机："}
              </p>
              <pre className="code-panel mt16">{agentBootstrapCommand}</pre>
            </>
          )}
          {location.protocol !== "https:" && (
            <Notice tone="orange">
              此站点尚未配置 HTTPS。请先使用域名和 TLS
              部署网站，再复制安装命令；Agent 不接受公网明文 HTTP。
            </Notice>
          )}
          {!token.freshReset && (
            <CopyButton
              onCopy={() => copyText(agentBootstrapCommand)}
              label="复制首次安装命令"
              onError={setMessage}
            />
          )}
          {kind === "agents" && (
            <>
              <p className="mt16">
                已有节点全新重装（旧中转与现有连接将中断）：
              </p>
              <pre className="code-panel mt16">{relayFreshResetCommand}</pre>
              <CopyButton
                onCopy={() => copyText(relayFreshResetCommand)}
                label="复制全新重装命令"
                onError={setMessage}
              />
            </>
          )}
          <pre className="code-panel mt16">
            {token.token || token.enrollmentToken}
          </pre>
          <CopyButton
            className="mt16"
            text={token.token || token.enrollmentToken || ""}
            label="复制令牌"
            onError={setMessage}
          />
        </Modal>
      )}
      {upgradeExecutorHelp && kind === "executors" && (
        <ExecutorUpgradeHelpModal
          row={upgradeExecutorHelp}
          agentBootstrapCommand={agentBootstrapCommand}
          onClose={() => setUpgradeExecutorHelp(null)}
          onError={setMessage}
        />
      )}
      {singleUpgradeRow && isAgentKind && (
        <SingleUpgradeModal
          kind={kind as "executors" | "agents"}
          row={singleUpgradeRow}
          targetVersion={upgradeTargetVersion}
          linkedRoutes={
            kind === "agents" ? agentLinkedRoutes(singleUpgradeRow.id) : []
          }
          affectedRules={
            kind === "agents" ? agentRuleCount([singleUpgradeRow.id]) : 0
          }
          onClose={() => setSingleUpgradeRow(null)}
          onSuccess={(msg) => {
            setSingleUpgradeRow(null);
            setMessage("");
            setSuccess(msg);
            reload();
          }}
        />
      )}
      {batchUpgradeOpen && isAgentKind && selectedUpgradeRows.length > 0 && (
        <BatchUpgradeModal
          kind={kind as "executors" | "agents"}
          selectedRows={selectedUpgradeRows}
          targetVersion={upgradeTargetVersion}
          agentLinkedRoutes={kind === "agents" ? agentLinkedRoutes : undefined}
          agentRuleCount={kind === "agents" ? agentRuleCount : undefined}
          onClose={() => setBatchUpgradeOpen(false)}
          onSuccess={(msg) => {
            setBatchUpgradeOpen(false);
            setSelectedUpgradeIds([]);
            setMessage("");
            setSuccess(msg);
            reload();
          }}
        />
      )}
      {resolveUpgradeRow && isAgentKind && (
        <ResolveUpgradeModal
          kind={kind as "executors" | "agents"}
          row={resolveUpgradeRow}
          onClose={() => setResolveUpgradeRow(null)}
          onSuccess={(msg) => {
            setResolveUpgradeRow(null);
            setMessage("");
            setSuccess(msg);
            reload();
          }}
        />
      )}
      {confirmCancelRow && isAgentKind && (
        <ConfirmModal
          title={`取消升级：${confirmCancelRow.name}`}
          message="确认取消该节点的待执行升级？若节点已经开始下载或安装，服务端将拒绝取消以确保安全。"
          confirmLabel="确认取消升级"
          busy={upgradeActionBusy}
          onConfirm={() => void confirmCancelUpgrade()}
          onClose={() => setConfirmCancelRow(null)}
        />
      )}
      {confirmCancelBatchId && isAgentKind && (
        <ConfirmModal
          title="取消批量顺序升级"
          message="确认取消剩余批量升级队列？已进入安装阶段的节点不受影响，将继续完成并回报状态。"
          confirmLabel="确认取消剩余"
          busy={upgradeActionBusy}
          onConfirm={() => void confirmCancelBatch()}
          onClose={() => setConfirmCancelBatchId("")}
        />
      )}
    </>
  );
}

export function CodesPage({ invitations = false }: { invitations?: boolean }) {
  const url = "/api/admin/" + (invitations ? "invitations" : "cards"),
    key = invitations ? "invitations" : "cards";
  const { data, error, reload } = useData(
      url + (invitations ? "" : "?status=all"),
    ),
    [selected, setSelected] = useState<string[]>([]),
    [query, setQuery] = useState(""),
    [status, setStatus] = useState(""),
    [creating, setCreating] = useState(false),
    [message, setMessage] = useState(""),
    [editing, setEditing] = useState<RecordData | null>(null);
  const rows = array(data, key)
    .map((x) =>
      invitations
        ? {
            ...x,
            status: x.archived
              ? "archived"
              : !x.enabled
                ? "disabled"
                : (x.uses?.length || 0) >= x.maxUses
                  ? "used"
                  : "active",
          }
        : x,
    )
    .filter(
      (x) =>
        (!query ||
          JSON.stringify(x).toLowerCase().includes(query.toLowerCase())) &&
        (status ? x.status === status : x.status !== "archived"),
    );
  // A bulk action applies only to rows the current filter shows: narrowing
  // the search or status drops hidden rows from the selection.
  const visibleIds = rows.map((x) => x.id).join(",");
  useEffect(() => {
    const visible = new Set(visibleIds.split(","));
    setSelected((current) => {
      const kept = current.filter((id) => visible.has(id));
      return kept.length === current.length ? current : kept;
    });
  }, [visibleIds]);
  async function batch(action: string) {
    if (!selected.length) return;
    if (
      action === "delete" &&
      !confirm("删除所选未使用代码；已使用代码将保留使用记录并归档。")
    )
      return;
    try {
      const r = await post(url + "/batch", { ids: selected, action });
      if (action === "export") download(r, `${key}-export.json`);
      reload();
      setSelected([]);
    } catch (e) {
      setMessage((e as Error).message);
    }
  }
  function usage(c: RecordData) {
    const used = c.usedCount ?? c.uses?.length ?? (c.usedAt ? 1 : 0);
    const limit = c.maxUses ?? 1;
    return `${used} / ${limit === 0 ? "不限" : limit}`;
  }
  return (
    <>
      <Header
        title={invitations ? "邀请码管理" : "兑换码管理"}
        sub={
          invitations
            ? "邀请码仅用于注册；每码使用次数独立计算。"
            : "兑换码只兑换枫叶，不直接兑换权益。每个码可设置使用总次数，同一用户不能重复使用同一码。"
        }
      >
        <Button primary onClick={() => setCreating(true)}>
          批量生成
        </Button>
      </Header>
      <ErrorNotice error={error || message} />
      <div className="filterbar">
        <input
          aria-label="搜索代码"
          placeholder="搜索完整代码 / 批次"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        <select
          aria-label="状态筛选"
          value={status}
          onChange={(e) => setStatus(e.target.value)}
        >
          <option value="">未归档记录</option>
          {[
            ["active", "可使用 / 启用"],
            ["disabled", "停用"],
            ["used", "已使用"],
            ["archived", "已删除（归档）"],
          ].map(([x, label]) => (
            <option key={x} value={x}>
              {label}
            </option>
          ))}
        </select>
      </div>
      <div className="actions mt16">
        <span>已选择 {selected.length} 项</span>
        {[
          ["enable", "启用"],
          ["disable", "停用"],
          ["export", "导出所选"],
          ["delete", "删除"],
        ].map(([v, n]) => (
          <Button
            disabled={!selected.length}
            key={v}
            onClick={() => void batch(v)}
          >
            {n}
          </Button>
        ))}
        <Button onClick={() => setSelected([])}>清除选择</Button>
        <Button onClick={() => download({ [key]: rows }, `${key}-all.json`)}>
          导出当前筛选
        </Button>
      </div>
      <div className="card flush mt16">
        <Table
          headers={[
            <input
              type="checkbox"
              aria-label="全选筛选结果"
              checked={
                rows.length > 0 && rows.every((x) => selected.includes(x.id))
              }
              onChange={(e) =>
                setSelected(e.target.checked ? rows.map((x) => x.id) : [])
              }
            />,
            invitations ? "完整邀请码" : "完整兑换码",
            invitations ? "使用次数" : "枫叶",
            ...(!invitations ? ["使用次数"] : []),
            "状态",
            "批次",
            ...(!invitations ? ["最近使用用户", "最近使用时间"] : []),
            "操作",
          ]}
          rows={rows.map((c) => [
            <input
              type="checkbox"
              aria-label={"选择 " + c.code}
              checked={selected.includes(c.id)}
              onChange={(e) =>
                setSelected(
                  e.target.checked
                    ? [...selected, c.id]
                    : selected.filter((x) => x !== c.id),
                )
              }
            />,
            <span className="mono">{c.code}</span>,
            invitations ? usage(c) : `${leaves(c.amountCents)}枫叶`,
            ...(!invitations ? [usage(c)] : []),
            (
              {
                active: "可使用 / 启用",
                disabled: "停用",
                draining: "等待现有任务完成（不接新任务）",
                used: "次数已用尽",
                archived: "已归档",
              } as Record<string, string>
            )[c.status] || c.status,
            c.batch || c.note || "—",
            ...(!invitations
              ? [
                  c.uses?.at(-1)?.userEmail || c.usedByEmail || c.usedBy || "—",
                  date(c.uses?.at(-1)?.usedAt || c.usedAt),
                ]
              : []),
            <div className="actions">
              <Button
                onClick={() =>
                  void copyText(c.code).catch((e) => setMessage(e.message))
                }
              >
                复制
              </Button>
              <Button onClick={() => setEditing(c)}>次数与记录</Button>
            </div>,
          ])}
        />
      </div>
      {creating && (
        <Modal
          title={invitations ? "批量生成邀请码" : "批量生成兑换码"}
          onClose={() => setCreating(false)}
        >
          <AsyncForm
            label="生成"
            onSubmit={(f) =>
              post(url, {
                count: Number(f.get("count")),
                ...(invitations
                  ? {
                      maxUses: Number(f.get("maxUses")),
                      note: String(f.get("batch")),
                    }
                  : {
                      amountCents: leafCents(f.get("amount"), 1),
                      maxUses: Number(f.get("maxUses")),
                    }),
                batch: String(f.get("batch")),
              })
            }
            onDone={() => {
              setCreating(false);
              reload();
            }}
          >
            <Field
              label="生成数量"
              name="count"
              type="number"
              min={1}
              // Server limits: 100 invitation codes, 1000 card codes per batch.
              max={invitations ? 100 : 1000}
              defaultValue={5}
              required
            />
            {invitations ? (
              <Field
                label="每个码允许使用次数"
                name="maxUses"
                type="number"
                min={1}
                max={10000}
                step="1"
                defaultValue={1}
                required
              />
            ) : (
              <>
                <Field
                  label="每个兑换码枫叶"
                  name="amount"
                  type="number"
                  min={1}
                  step="1"
                  defaultValue={10}
                  required
                />
                <Field
                  label="每个兑换码允许使用次数（0 不限）"
                  name="maxUses"
                  type="number"
                  min={0}
                  step="1"
                  defaultValue={1}
                  required
                />
                <p className="muted">同一用户不能重复使用同一个兑换码。</p>
              </>
            )}
            <Field label="批次 / 备注" name="batch" />
          </AsyncForm>
        </Modal>
      )}
      {editing && (
        <Modal
          title={invitations ? "邀请码使用次数与记录" : "兑换码使用次数与记录"}
          onClose={() => setEditing(null)}
        >
          <p className="mono">{editing.code}</p>
          {invitations ? (
            <AsyncForm
              onSubmit={(f) =>
                post(
                  url + "/" + editing.id,
                  {
                    maxUses: Number(f.get("maxUses")),
                    enabled: editing.enabled,
                    note: editing.note || "",
                  },
                  "PUT",
                )
              }
              onDone={() => {
                setEditing(null);
                reload();
              }}
            >
              <Field
                label="允许使用次数"
                type="number"
                name="maxUses"
                defaultValue={editing.maxUses}
                min={1}
              />
            </AsyncForm>
          ) : (
            <Notice>
              已使用{" "}
              {editing.usedCount ??
                editing.uses?.length ??
                (editing.usedAt ? 1 : 0)}{" "}
              次； 允许总次数{" "}
              {editing.maxUses === 0 ? "不限" : (editing.maxUses ?? 1)} 次。
              同一用户不能重复使用同一码；总次数在生成时设定。
            </Notice>
          )}
          <Table
            headers={["用户", "使用时间"]}
            rows={(editing.uses || []).map((v: RecordData) => [
              // The server records the registered email as "user".
              v.user || v.userEmail || v.email || v.userId || "—",
              date(v.at || v.usedAt || v.createdAt),
            ])}
          />
        </Modal>
      )}
    </>
  );
}

const featureNames: Record<string, string> = {
  register: "公开注册",
  invite: "注册需要邀请码",
  deploy: "部署 MSBOOST",
  relay: "自备中转配置",
  dd: "DD 系统",
  paidCreate: "新增捐赠权益中转",
  planSale: "权益兑换",
  cards: "兑换码兑换",
  paywx: "微信支付",
  payali: "支付宝支付",
  monitor: "用户线路监控",
  localSave: "免费配置本机自动保存",
  publicArticles: "公开文章区（主页 / 文章页）",
  attachments: "文章附件下载",
  maintenance: "维护模式",
  registrationEmailVerificationRequired: "注册时必须验证邮箱",
  freeToolsRequireVerifiedEmail: "免费工具仅限已验证邮箱用户",
  purchaseRequireVerifiedEmail: "兑换权益必须验证邮箱",
};
export function Settings({ onRefresh }: { onRefresh: () => void }) {
  const { data, error, loading, reload } = useData("/api/admin/settings");
  const [tab, setTab] = useState(() => {
      // A link such as the launcher page's "去系统设置填写" picks the tab
      // once. It is cleared in an effect: StrictMode calls this twice, and
      // clearing here made the second call lose the requested tab.
      try {
        return sessionStorage.getItem(settingsTabKey) || "features";
      } catch {
        return "features";
      }
    }),
    [values, setValues] = useState<RecordData>({});
  useEffect(() => {
    try {
      sessionStorage.removeItem(settingsTabKey);
    } catch {
      // Storage unavailable: nothing was stored.
    }
  }, []);
  const [loadedSettings, setLoadedSettings] = useState<RecordData | null>(null);
  // Reload deliberately removes the editable form. Keep the completed write's
  // feedback here so it survives both that read and a failed refresh.
  const [saved, setSaved] = useState(false);
  const [dirty, setDirty] = useState(false);
  const activeTab = useRef(tab);
  function sectionSaved() {
    if (activeTab.current === tab) setDirty(false);
    onRefresh();
  }
  function settingsSaved(refresh = true) {
    setSaved(true);
    setDirty(false);
    reload();
    if (refresh) onRefresh();
  }
  useEffect(() => {
    if (data) {
      setValues(data.settings || data);
      setLoadedSettings(data);
      setDirty(false);
    }
  }, [data]);
  const settingsGroups: { label: string; tabs: [string, string][] }[] = [
    {
      label: "站点与开关",
      tabs: [
        ["features", "功能开关"],
        ["site", "主页与 SEO"],
      ],
    },
    {
      label: "安全与邮件",
      tabs: [
        ["registration", "注册与验证"],
        ["captcha", "人机验证"],
        ["smtp", "SMTP 邮箱"],
        ["limits", "操作限额"],
      ],
    },
    {
      label: "中转与校验",
      tabs: [
        ["relayCodes", "中转码"],
        ["relayVerify", "中转校验"],
        ["relayProbe", "探针"],
        ["gostMirrors", "中转加速站"],
      ],
    },
    {
      label: "客户端软件",
      tabs: [
        ["launcher", "MSBOOST 启动器"],
        ["localApp", "MSBOOST 本地版"],
      ],
    },
    {
      label: "节点维护",
      tabs: [
        ["nodeUpgrade", "升级节点"],
        ["agentUpgrade", "Agent 一键升级"],
      ],
    },
  ];
  const keys =
    tab === "registration"
      ? [
          "register",
          "invite",
          "registrationEmailVerificationRequired",
          "freeToolsRequireVerifiedEmail",
          "purchaseRequireVerifiedEmail",
        ]
      : Object.keys(featureNames).filter(
          (k) =>
            ![
              "register",
              "invite",
              "registrationEmailVerificationRequired",
              "freeToolsRequireVerifiedEmail",
              "purchaseRequireVerifiedEmail",
            ].includes(k),
        );
  // Do not serialize unchecked defaults or stale values before the latest
  // successful read has been copied into the editable form.
  if (loading || error || !data || loadedSettings !== data) {
    return (
      <>
        <Header title="系统设置" sub="功能开关由服务端即时校验。" />
        {saved && <Notice tone="green">设置已保存</Notice>}
        <ErrorNotice error={error} />
        {loading || !error ? (
          <Notice>正在读取系统设置…</Notice>
        ) : (
          <Button onClick={reload}>重新读取设置</Button>
        )}
      </>
    );
  }
  return (
    <>
      <Header
        title="系统设置"
        sub="14 项设置按 5 组归类，功能开关由服务端即时校验。"
      >
        {dirty && <Badge tone="orange">有未保存修改</Badge>}
      </Header>
      {saved && <Notice tone="green">设置已保存</Notice>}
      <ErrorNotice error={error} />
      <div className="settings-groups tabs" aria-label="系统设置分组">
        {settingsGroups.map((group) => (
          <div className="settings-group" key={group.label}>
            <span className="settings-group-label">{group.label}</span>
            <div className="settings-group-tabs">
              {group.tabs.map(([k, t]) => (
                <button
                  type="button"
                  className={tab === k ? "active" : ""}
                  key={k}
                  onClick={() => {
                    if (tab === k) return;
                    activeTab.current = k;
                    setSaved(false);
                    setDirty(false);
                    setTab(k);
                  }}
                >
                  {t}
                  {tab === k && dirty && (
                    <span className="dirty-dot" aria-label="未保存" />
                  )}
                </button>
              ))}
            </div>
          </div>
        ))}
      </div>
      <div
        className="card mt16"
        key={tab}
        onInput={() => setDirty(true)}
        onChange={() => setDirty(true)}
      >
        {tab === "site" ? (
          <SiteSettings onSaved={() => settingsSaved(false)} />
        ) : tab === "relayCodes" ? (
          <RelayCodeSettings onSaved={sectionSaved} />
        ) : tab === "launcher" ? (
          <LauncherSettings onSaved={sectionSaved} />
        ) : tab === "localApp" ? (
          <LauncherSettings product="localApp" onSaved={sectionSaved} />
        ) : tab === "nodeUpgrade" ? (
          <NodeUpgradeSettings onSaved={sectionSaved} />
        ) : tab === "agentUpgrade" ? (
          <AgentUpgradeSettings onSaved={sectionSaved} />
        ) : tab === "relayVerify" ? (
          <RelayVerifySettings onSaved={sectionSaved} />
        ) : tab === "relayProbe" ? (
          <RelayProbeSettings onSaved={sectionSaved} />
        ) : tab === "gostMirrors" ? (
          <GostMirrorSettings onSaved={sectionSaved} />
        ) : tab === "captcha" ? (
          <AsyncForm
            onSubmit={async (f) => {
              setSaved(false);
              await post(
                "/api/admin/settings",
                {
                  turnstile: f.get("enabled") === "on",
                  turnstileSiteKey: f.get("siteKey"),
                  turnstileSecret: f.get("secret"),
                },
                "PUT",
              );
            }}
            onDone={settingsSaved}
          >
            <Field
              label="Turnstile Site Key"
              name="siteKey"
              defaultValue={values.turnstileSiteKey}
            />
            <Field
              label="Turnstile Secret Key（留空保留）"
              type="password"
              name="secret"
              autoComplete="new-password"
            />
            <Check
              label="启用 Cloudflare Turnstile"
              name="enabled"
              defaultChecked={values.turnstile}
            />
            <Notice>
              请先在 Cloudflare
              配置本站域名。启用后，登录、注册与注册邮件发送均需真实验证。
            </Notice>
          </AsyncForm>
        ) : tab === "smtp" ? (
          <AsyncForm
            label="发送测试邮件并保存"
            onSubmit={async (f) => {
              setSaved(false);
              await post("/api/admin/smtp/test", {
                smtpConfig: {
                  host: f.get("host"),
                  port: Number(f.get("port")),
                  username: f.get("username"),
                  sender: f.get("sender"),
                  name: f.get("name"),
                  secret: f.get("secret"),
                  encryption: f.get("encryption"),
                },
              });
            }}
            onDone={settingsSaved}
          >
            <div className="form-grid">
              <Field
                label="SMTP 主机"
                name="host"
                defaultValue={values.smtpConfig?.host}
                required
              />
              <Field
                label="端口"
                name="port"
                type="number"
                defaultValue={values.smtpConfig?.port || 465}
                required
              />
              <Field
                label="SMTP 登录账号"
                type="email"
                name="username"
                defaultValue={
                  values.smtpConfig?.username || values.smtpConfig?.sender
                }
                hint="用于 SMTP 身份验证；旧配置默认沿用原发件邮箱。"
                required
              />
              <Field
                label="发件邮箱 From"
                type="email"
                name="sender"
                defaultValue={values.smtpConfig?.sender}
                hint="收件人看到的发件地址，可填写服务商允许的别名邮箱。"
                required
              />
              <Field
                label="发件人显示名称"
                name="name"
                defaultValue={values.smtpConfig?.name}
              />
              <Field
                label="授权码 / 密码（留空保留）"
                type="password"
                name="secret"
                autoComplete="new-password"
              />
              <Select
                label="加密方式"
                name="encryption"
                defaultValue={values.smtpConfig?.encryption || "tls"}
              >
                <option value="tls">TLS</option>
                <option value="starttls">STARTTLS</option>
              </Select>
            </div>
            <Notice>
              使用 Spaceship 别名邮箱作为 From 前，请先在 Spaceship
              邮箱服务端配置并允许该别名发件。提交后将向当前管理员邮箱发送测试邮件；SMTP
              服务器接受后才会保存配置。请再核对收件箱实际显示的 From。
            </Notice>
          </AsyncForm>
        ) : tab === "limits" ? (
          <AsyncForm
            onSubmit={(f) => {
              setSaved(false);
              return post(
                "/api/admin/settings",
                {
                  limits: Object.fromEntries(
                    ["deploy", "relay", "dd", "fingerprint"].map((k) => [
                      k,
                      {
                        minutes: Number(f.get(k + "Minutes")),
                        count: Number(f.get(k + "Count")),
                      },
                    ]),
                  ),
                },
                "PUT",
              );
            }}
            onDone={() => settingsSaved(false)}
          >
            <div className="grid2">
              {["deploy", "relay", "dd", "fingerprint"].map((k) => (
                <div key={k}>
                  <h3>
                    {
                      (
                        {
                          deploy: "部署 MSBOOST",
                          relay: "自备中转",
                          dd: "DD 系统",
                          fingerprint: "SSH 指纹检查",
                        } as Record<string, string>
                      )[k]
                    }
                  </h3>
                  <div className="form-grid mt16">
                    <Field
                      label="窗口（分钟）"
                      type="number"
                      name={k + "Minutes"}
                      min={1}
                      defaultValue={
                        values.limits?.[k]?.minutes ||
                        (k === "fingerprint" ? 30 : 15)
                      }
                    />
                    <Field
                      label="允许次数"
                      type="number"
                      name={k + "Count"}
                      min={1}
                      defaultValue={
                        values.limits?.[k]?.count ||
                        (k === "fingerprint" ? 10 : 5)
                      }
                    />
                  </div>
                </div>
              ))}
            </div>
          </AsyncForm>
        ) : (
          <AsyncForm
            onSubmit={() => {
              setSaved(false);
              return post(
                "/api/admin/settings",
                Object.fromEntries(keys.map((k) => [k, !!values[k]])),
                "PUT",
              );
            }}
            onDone={settingsSaved}
          >
            {tab === "registration" && (
              <Notice tone="orange">
                注册验证与免费工具验证相互独立。关闭验证策略不会把未验证用户标记为已验证。
              </Notice>
            )}
            <div className="setting-list">
              {keys.map((k) => (
                <Check
                  key={k}
                  label={featureNames[k]}
                  checked={!!values[k]}
                  onChange={(e) =>
                    setValues({ ...values, [k]: e.target.checked })
                  }
                />
              ))}
            </div>
          </AsyncForm>
        )}
      </div>
    </>
  );
}
const stageRoleLabels: Record<string, string> = {
  single: "单跳",
  entry: "入口",
  hop: "中间跳",
  exit: "出口",
};

export function AdminRules() {
  const initialFilter = peekPageFilter("rules");
  const [query, setQuery] = useState(() => initialFilter?.q || ""),
    [agentFilter, setAgentFilter] = useState(
      () => initialFilter?.agentId || "",
    ),
    [agentFilterName, setAgentFilterName] = useState(
      () => initialFilter?.agentName || "",
    ),
    [state, setState] = useState(""),
    [route, setRoute] = useState(""),
    [verifyFilter, setVerifyFilter] = useState(""),
    [message, setMessage] = useState(""),
    [selectedID, setSelectedID] = useState(""),
    [busy, setBusy] = useState(false),
    [hopLoading, setHopLoading] = useState(false),
    [hopError, setHopError] = useState(""),
    [hopStatus, setHopStatus] = useState<RecordData | null>(null);
  useEffect(() => {
    clearPageFilter("rules");
  }, []);
  useEffect(() => {
    setHopStatus(null);
    setHopError("");
  }, [selectedID]);
  const rulesUrl = agentFilter
    ? `/api/admin/user-rules?agentId=${encodeURIComponent(agentFilter)}`
    : "/api/admin/user-rules";
  const { data, error, loading, reload } = useData(rulesUrl),
    {
      data: accounting,
      error: accountingError,
      reload: reloadAccounting,
    } = useData("/api/admin/relay-accounting");
  const rules = array(data, "rules");
  const selected = rules.find((r) => r.id === selectedID);
  async function loadHopStatus(ruleID: string) {
    setHopLoading(true);
    setHopError("");
    try {
      const res = await api<RecordData>(
        `/api/admin/user-rules/${encodeURIComponent(ruleID)}/hop-status`,
      );
      setHopStatus(res);
    } catch (e) {
      setHopError((e as Error).message);
    } finally {
      setHopLoading(false);
    }
  }
  const states: Record<string, string> = {
    active: "配置已确认",
    pending: "待确认",
    syncing: "同步中",
    paused: "暂停请求已记录",
    pausing: "停止待确认",
    revoking: "撤销待确认",
    failed: "执行失败",
    suspended: "账号停用",
    quota_exhausted: "流量耗尽",
    unavailable: "权益 / 线路不可用",
    awaiting_front: "前置机配置中",
    recovery_required: "恢复核对中",
    config_error: "配置异常，待核对",
    firewall_pending: "节点防火墙待处理",
  };
  const status = (r: RecordData) => relayStatus(r).label;
  const rows = rules.filter(
    (r) =>
      (!query ||
        `${r.userEmail} ${r.userId} ${r.id} ${r.routeName} ${r.targetHost} ${associatedSegments(r).map((seg: RecordData) => `${seg.agentName || ""} ${seg.agentId || ""}`).join(" ")}`
          .toLowerCase()
          .includes(query.toLowerCase())) &&
      (!state || r.state === state) &&
      (!route || r.routeId === route) &&
      matchesVerifyFilter(r, verifyFilter),
  );
  useVisibleInterval(() => {
    reload();
    reloadAccounting();
  }, 5000);
  async function change(r: RecordData, action: "pause" | "resume" | "delete") {
    if (relayNeedsRecovery(r)) {
      setMessage(
        "此规则正在恢复核对；端口及旧目标保留，请先独立核对或隔离旧节点。",
      );
      return;
    }
    if (
      !confirm(
        action === "delete"
          ? `请求撤销 ${r.userEmail || r.userId} 在 ${r.routeName} 的中转并删除服务器配置？等待节点确认停止后才会释放端口及旧目标；节点离线时保留待处理状态。`
          : `${action === "pause" ? "暂停" : "恢复"} ${r.userEmail || r.userId} 在 ${r.routeName} 的中转？`,
      )
    )
      return;
    setBusy(true);
    setMessage("");
    try {
      const url = `/api/admin/user-rules/${encodeURIComponent(r.id)}`;
      if (action === "delete") await api(url, { method: "DELETE" });
      else await post(url, { paused: action === "pause" }, "PATCH");
      reload();
    } catch (e) {
      setMessage((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  function actions(r: RecordData) {
    const blocked =
      busy ||
      relayNeedsRecovery(r) ||
      ["revoking", "awaiting_front"].includes(r.state);
    return (
      <div className="actions">
        <Button
          disabled={blocked}
          onClick={() =>
            void change(r, r.state === "paused" ? "resume" : "pause")
          }
        >
          {r.state === "paused" ? "恢复" : "暂停"}
        </Button>
        <Button
          disabled={busy || relayNeedsRecovery(r) || r.state === "revoking"}
          onClick={() => void change(r, "delete")}
        >
          撤销 / 删除
        </Button>
      </div>
    );
  }
  return (
    <>
      <Header
        title="用户中转"
        sub="管理连接与业务运行分开展示。配置需全链路确认；停止与资源释放按各节点协议核对，不以失联直接推定业务停止。"
      >
        <Button
          onClick={() => {
            reload();
            reloadAccounting();
          }}
        >
          刷新
        </Button>
      </Header>
      <ErrorNotice error={error || message} />
      {accountingError && (
        <Notice tone="orange">账务核对概览暂不可用：{accountingError}</Notice>
      )}
      {relayAccountingVisible(accounting) && (
        <details className="card mt16" aria-label="账务核对概览">
          <summary>账务核对概览（只读）</summary>
          <Notice tone="orange">
            历史周期流量按原权益周期归属，不混扣新权益；待核对流量未自动调账，当前没有自动调账操作。
          </Notice>
          <p className="mt16">
            待核对流量：
            {Number(accounting?.reviewBytes || 0).toLocaleString("zh-CN")}{" "}
            字节；待核对样本：{accounting?.reviewSamples || 0}；计量降级节点：
            {accounting?.degradedAgents || 0}。
          </p>
          {accounting?.message && (
            <p className="muted mt8">{accounting.message}</p>
          )}
          <Table
            headers={[
              "用户 ID",
              "权益周期版本",
              "已确认流量（字节）",
              "待核对流量（字节）",
            ]}
            rows={array(accounting, "periods").map((period) => [
              period.userId,
              period.entitlementVersion,
              Number(period.confirmedBytes || 0).toLocaleString("zh-CN"),
              Number(period.reviewBytes || 0).toLocaleString("zh-CN"),
            ])}
          />
        </details>
      )}
      <div className="filterbar">
        <input
          aria-label="搜索用户中转"
          placeholder="邮箱 / 用户 ID / 规则 ID / 节点名 / 目标"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        {agentFilter && (
          <div className="actions">
            <Badge tone="orange">
              节点筛选：{agentFilterName || agentFilter}
            </Badge>
            <Button
              className="small"
              onClick={() => {
                setAgentFilter("");
                setAgentFilterName("");
              }}
            >
              清除节点筛选
            </Button>
          </div>
        )}
        <select
          aria-label="按线路筛选"
          value={route}
          onChange={(e) => setRoute(e.target.value)}
        >
          <option value="">全部线路</option>
          {route && !rules.some((r) => r.routeId === route) && (
            <option value={route}>所选线路（0 条）</option>
          )}
          {[
            ...new Map(rules.map((r) => [r.routeId, r.routeName])).entries(),
          ].map(([id, name]) => (
            <option key={id} value={id}>
              {name}
            </option>
          ))}
        </select>
        <select
          aria-label="按规则状态筛选"
          value={state}
          onChange={(e) => setState(e.target.value)}
        >
          <option value="">全部状态</option>
          {state && !rules.some((r) => r.state === state) && (
            <option value={state}>{states[state] || state}（0 条）</option>
          )}
          {[...new Set(rules.map((r) => r.state))].map((v) => (
            <option key={v} value={v}>
              {states[v] || v}
            </option>
          ))}
        </select>
        <select
          aria-label="按目标校验筛选"
          value={verifyFilter}
          onChange={(e) => setVerifyFilter(e.target.value)}
        >
          {verifyFilterOptions.map(([value, name]) => (
            <option key={value} value={value}>
              {name}
            </option>
          ))}
        </select>
      </div>
      <div className="card flush mt16">
        <Table
          loading={loading}
          error={error}
          headers={[
            "用户邮箱",
            "线路",
            "目标",
            "每规则限速",
            "管理 / 运行报告",
            "目标校验",
            "计费流量",
            "操作",
          ]}
          rows={rows.map((r) => [
            <span title={r.userId}>{r.userEmail || r.userId}</span>,
            r.routeName,
            `${r.targetHost}:${r.targetPort}`,
            `${r.effectiveRateMbps} Mbps`,
            <span>
              {status(r)}
              <small className="muted">
                {" "}
                · {r.readySegments}/{r.totalSegments} 已确认
              </small>
              <small className="muted">
                {relayStatus(r).controlLabel}；最后报告：
                {relayStatus(r).runtimeLabel}（
                {r.runtimeObservedAt ? date(r.runtimeObservedAt) : "无报告时间"}
                ）
                {relayStatus(r).control !== "online" ? "；当前业务待核实" : ""}
              </small>
              {relayStatus(r).stopText && (
                <small>{relayStatus(r).stopText}</small>
              )}
              <span className="actions wrap mt8">
                <RuleChangeBadges rule={r} />
              </span>
            </span>,
            <VerifyBadge verify={r.verify} />,
            (Number(r.trafficBytes || 0) / 1e9).toFixed(2) + " GB",
            <div className="actions">
              <Button onClick={() => setSelectedID(r.id)}>详情</Button>
              {actions(r)}
            </div>,
          ])}
        />
      </div>
      {selectedID && (
        <Modal title="用户中转详情" onClose={() => setSelectedID("")}>
          <ErrorNotice error={message} />
          {selected ? (
            <>
              <p>
                {selected.userEmail || selected.userId} · {selected.routeName}
              </p>
              <p className="muted mt8">
                规则 ID：{selected.id} · 版本 {selected.version}
              </p>
              <p className="mt16">
                入口 {selected.entryAddress}:{selected.entryPort} → 目标{" "}
                {selected.targetHost}:{selected.targetPort}
              </p>
              <p className="mt16">
                当前配置：上下行各 {selected.effectiveRateMbps} Mbps。
                {selected.appliedRateMbps > 0
                  ? `最近全链路已确认 ${selected.appliedRateMbps} Mbps 配置，不代表实时业务探测结果。`
                  : "尚未确认全链路生效。"}
              </p>
              <p className="mt8">状态：{status(selected)}</p>
              <RelayStatusDetail rule={selected} />
              <AdminRuleChange rule={selected} onChanged={reload} />
              <AdminRuleVerify rule={selected} onChanged={reload} />
              <div className="between mt16">
                <h3>逐段状态与策略</h3>
                <Button
                  className="small soft"
                  disabled={hopLoading}
                  onClick={() => void loadHopStatus(selected.id)}
                >
                  {hopLoading ? "汇总中…" : "逐跳状态体检"}
                </Button>
              </div>
              <ErrorNotice error={hopError} />
              {hopStatus && hopStatus.ruleId === selected.id && (
                <section
                  className="card mt16"
                  aria-label="逐跳状态体检结果"
                >
                  <div className="between wrap">
                    <strong>只读逐跳状态汇总</strong>
                    <div className="actions">
                      {hopStatus.legacyEntryBilling && (
                        <Badge tone="orange">旧版入口计费</Badge>
                      )}
                      <Badge
                        tone={
                          hopStatus.targetProbe?.hasData
                            ? hopStatus.targetProbe.ok
                              ? "green"
                              : "red"
                            : ""
                        }
                      >
                        出口探针：{hopStatus.targetProbe?.summary || "暂无数据"}
                      </Badge>
                    </div>
                  </div>
                  <div className="hop-grid">
                    {(hopStatus.hops || []).map((h: RecordData) => (
                      <div
                        className={`hop-card ${h.healthy ? "" : "warn"}`}
                        key={`${h.index}:${h.agentId}`}
                      >
                        <div className="between">
                          <strong title={h.agentId}>
                            第 {h.index} 段 · {h.agentName}
                          </strong>
                          <div className="actions">
                            <Badge>
                              {stageRoleLabels[h.stageRole] || h.stageRole}
                            </Badge>
                            {h.billing && <Badge tone="orange">计费点</Badge>}
                          </div>
                        </div>
                        <div>
                          端口：<code>:{h.listenPort}</code>
                          {h.udp ? "（TCP + UDP）" : "（TCP）"} · {h.rateMbps}{" "}
                          Mbps
                        </div>
                        <div>入站策略：{h.allowedSourcesSummary}</div>
                        <div>
                          同步：{h.online ? "在线" : "离线"} · ACK{" "}
                          {h.ackState || "—"} · 代次 {h.appliedGeneration || 0}/
                          {h.configGeneration || 0}
                          {h.firewallStatus
                            ? ` · 防火墙 ${h.firewallStatus}`
                            : ""}
                        </div>
                        <Badge tone={h.healthy ? "green" : "red"}>
                          {h.diagnosis}
                        </Badge>
                      </div>
                    ))}
                  </div>
                  {(hopStatus.recommendations || []).length > 0 && (
                    <div className="mt16">
                      <Notice tone="orange">
                        {(hopStatus.recommendations || []).map(
                          (rec: string, idx: number) => (
                            <p key={idx}>{rec}</p>
                          ),
                        )}
                      </Notice>
                    </div>
                  )}
                </section>
              )}
              <div className="mt16">
                <Table
                  headers={[
                    "节点",
                    "角色 / 计费",
                    "入站源 IP 策略",
                    "监听端口",
                    "限速",
                    "节点确认",
                    "确认时间",
                    "停止状态",
                  ]}
                  rows={(selected.segments || []).map((seg: RecordData) => [
                    <span title={seg.agentId}>
                      <strong>{seg.agentName || seg.agentId}</strong>
                    </span>,
                    <div className="actions">
                      <Badge>
                        {stageRoleLabels[seg.stageRole] ||
                          seg.stageRole ||
                          "中转段"}
                      </Badge>
                      {(seg.billing || seg.runtime?.billing) && (
                        <Badge tone="orange">计费点</Badge>
                      )}
                    </div>,
                    seg.allowedSourcesSummary || "—",
                    seg.runtime?.listenPort ?? "—",
                    seg.runtime?.rateMbps != null
                      ? `${seg.runtime.rateMbps} Mbps`
                      : "—",
                    (
                      {
                        ready: "已确认",
                        pending: "待确认",
                        stopped: "已报告停止",
                        failed: "执行失败",
                      } as Record<string, string>
                    )[seg.ackState] || seg.ackState,
                    date(seg.ackAt),
                    relaySegmentStopText(seg),
                  ])}
                />
              </div>
              <Notice>
                上下行各自限速，每条规则独立。暂停与删除需要等待节点执行并确认；节点离线时请先恢复管理连接。
              </Notice>
              <div className="mt16">{actions(selected)}</div>
            </>
          ) : (
            <Notice>此规则已撤销归档或不再存在。</Notice>
          )}
        </Modal>
      )}
    </>
  );
}

// The server stores only these categories, never the SMTP server's reply.
const emailFailures: Record<string, string> = {
  render_failure: "邮件内容生成失败",
  credential_decrypt_failure: "SMTP 授权码无法解密，主密钥可能已更换",
  authentication_failure: "SMTP 登录失败，请检查登录账号和授权码",
  network_timeout: "连接 SMTP 服务器超时",
  network_failure: "无法连接 SMTP 服务器",
  tls_certificate_failure: "SMTP 服务器证书校验失败",
  tls_failure: "TLS 加密连接失败",
  delivery_failure: "SMTP 服务器拒收或发送中断",
};

export function EmailLog() {
  const [kind, setKind] = useState(""),
    [status, setStatus] = useState(""),
    [search, setSearch] = useState(""),
    [q, setQ] = useState("");
  // Search after a pause in typing instead of on every keystroke.
  useEffect(() => {
    const timer = setTimeout(() => setQ(search.trim()), 300);
    return () => clearTimeout(timer);
  }, [search]);
  const params = new URLSearchParams({ limit: "200" });
  if (kind) params.set("kind", kind);
  if (status) params.set("status", status);
  if (q) params.set("q", q);
  const { data, error, loading, reload } = useData(
    `/api/admin/email-log?${params}`,
  );
  const records = array(data, "records");
  const total = Number(data?.total) || 0;
  return (
    <>
      <Header
        title="邮件记录"
        sub="网站发出的每一封邮件：注册和邮箱验证码、找回密码、密码修改与中转提醒、SMTP 测试和整站备份提醒。"
      >
        <Button onClick={reload}>刷新</Button>
      </Header>
      <ErrorNotice error={error} />
      <div className="mb16">
        <Notice>
          「已发送」只表示 SMTP
          服务器已接收这封邮件，不代表已进入收件箱：邮件仍可能被退回或归入垃圾箱。记录不保存邮件正文、验证码、链接和
          SMTP 凭据
          {data
            ? `；保留 ${data.retentionDays} 天、最多约 ${data.maxRecords} 条，更早的记录自动删除。`
            : "。"}
        </Notice>
      </div>
      <div className="filterbar">
        <input
          type="search"
          aria-label="搜索收件人或主题"
          placeholder="收件邮箱 / 主题"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        <select
          aria-label="按类型筛选"
          value={kind}
          onChange={(e) => setKind(e.target.value)}
        >
          <option value="">全部类型</option>
          {array(data, "kinds").map((k) => (
            <option key={k.kind} value={k.kind}>
              {k.label}
            </option>
          ))}
        </select>
        <select
          aria-label="按结果筛选"
          value={status}
          onChange={(e) => setStatus(e.target.value)}
        >
          <option value="">全部结果</option>
          <option value="sent">已发送</option>
          <option value="failed">发送失败</option>
        </select>
      </div>
      <div className="card flush">
        <Table
          loading={loading}
          error={error}
          headers={["时间", "类型", "收件人", "主题", "结果"]}
          rows={records.map((r) => [
            date(r.createdAt),
            r.label || r.kind,
            r.recipient,
            r.subject || "—",
            r.status === "sent" ? (
              <Badge tone="green">已发送</Badge>
            ) : (
              <>
                <Badge tone="red">发送失败</Badge>
                <small>
                  {emailFailures[r.failure] || r.failure || "原因未记录"}
                </small>
              </>
            ),
          ])}
        />
      </div>
      {total > records.length && (
        <p className="muted mt8">
          共 {total} 条，显示最近 {records.length}{" "}
          条；可按类型、结果或收件人缩小范围。
        </p>
      )}
    </>
  );
}
