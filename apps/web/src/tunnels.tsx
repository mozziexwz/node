import { useEffect, useState } from "react";
import { Plus, ArrowUp, ArrowDown, X } from "lucide-react";
import { api, post, array, RecordData } from "./api";
import { clearPageFilter, peekPageFilter } from "./navigation";
import { LineInfoEditor, LineInfoSummary } from "./line-info";
import { lineInfoDraft, lineInfoPayload } from "./line-info-model";
import { saveWithPreview, useImpactConfirm } from "./change-impact";
import {
  Header,
  Button,
  Field,
  Select,
  Check,
  Notice,
  Table,
  DragHandle,
  Modal,
  Badge,
  Empty,
  ErrorNotice,
  AsyncForm,
  useData,
} from "./ui";

type Stage = {
  agentIds: string[];
  protocol: string;
  strategy: string;
  connectIp: string;
};
const newStage = (): Stage => ({
  agentIds: [],
  protocol: "tls",
  strategy: "round",
  connectIp: "",
});
const normalizeStage = (stage?: Partial<Stage> | null): Stage => {
  const fallback = newStage();
  return {
    agentIds: Array.isArray(stage?.agentIds) ? [...stage.agentIds] : [],
    protocol: stage?.protocol || fallback.protocol,
    strategy: stage?.strategy || fallback.strategy,
    connectIp: stage?.connectIp || "",
  };
};
const addresses = (node?: RecordData): string[] =>
  node
    ? [
        ...new Set<string>(
          [node.address, ...(node.addresses || [])].filter(Boolean),
        ),
      ]
    : [];
const modes: Record<string, string> = {
  both: "双向（上传 + 下载）",
  upload: "单向（仅上传）",
  download: "单向（仅下载）",
};

function ipFamily(addr: string): "ipv4" | "ipv6" | "domain" {
  const s = String(addr || "").trim();
  if (!s) return "domain";
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(s)) return "ipv4";
  if (s.includes(":")) return "ipv6";
  return "domain";
}

function nodeFamilies(node?: RecordData): Set<"ipv4" | "ipv6"> {
  const out = new Set<"ipv4" | "ipv6">();
  for (const a of addresses(node)) {
    const f = ipFamily(a);
    if (f === "ipv4" || f === "ipv6") out.add(f);
  }
  return out;
}

function targetConnectFamily(
  node: RecordData | undefined,
  pref: string,
  connectIp: string,
): "ipv4" | "ipv6" | null {
  if (connectIp) {
    const f = ipFamily(connectIp);
    return f === "ipv4" || f === "ipv6" ? f : null;
  }
  const fams = nodeFamilies(node);
  if (pref === "ipv4") return fams.has("ipv4") ? "ipv4" : null;
  if (pref === "ipv6") return fams.has("ipv6") ? "ipv6" : null;
  if (fams.has("ipv4")) return "ipv4";
  if (fams.has("ipv6")) return "ipv6";
  return null;
}

function crossFamilyWarnings(
  editing: RecordData,
  nodes: RecordData[],
): string[] {
  if (editing.type !== "tunnel") return [];
  const byId = new Map(nodes.map((n) => [n.id, n]));
  const stages: { label: string; agentIds: string[]; connectIp: string }[] = [
    {
      label: "入口",
      agentIds: editing.entryAgentId ? [editing.entryAgentId] : [],
      connectIp: "",
    },
    ...(editing.hops || []).map((h: Stage, i: number) => ({
      label: `第 ${i + 1} 跳`,
      agentIds: h.agentIds || [],
      connectIp: h.connectIp || "",
    })),
    {
      label: "出口",
      agentIds: editing.exit?.agentIds || [],
      connectIp: editing.exit?.connectIp || "",
    },
  ];
  const warns: string[] = [];
  for (let i = 1; i < stages.length; i++) {
    const prev = stages[i - 1],
      curr = stages[i];
    if (!prev.agentIds.length || !curr.agentIds.length) continue;
    for (const nextId of curr.agentIds) {
      const nextNode = byId.get(nextId);
      const nextFam = targetConnectFamily(
        nextNode,
        editing.addressPreference || "auto",
        curr.connectIp,
      );
      if (!nextFam) continue;
      for (const prevId of prev.agentIds) {
        const prevNode = byId.get(prevId);
        if (!prevNode) continue;
        const prevFams = nodeFamilies(prevNode);
        if (prevFams.size > 0 && !prevFams.has(nextFam)) {
          warns.push(
            `${prev.label}「${prevNode.name}」未登记 ${nextFam.toUpperCase()} 地址，但 ${curr.label}「${nextNode?.name || nextId}」将使用 ${nextFam.toUpperCase()} 连接，跳间无法直接互通。`,
          );
        }
      }
    }
  }
  return warns;
}

function StageFields({
  value,
  nodes,
  onChange,
}: {
  value: Stage;
  nodes: RecordData[];
  onChange: (stage: Stage) => void;
}) {
  const selected = nodes.filter((node) => value.agentIds.includes(node.id));
  const common = addresses(selected[0]).filter((ip) =>
    selected.every((node) => addresses(node).includes(ip)),
  );
  return (
    <>
      <div className="form-grid">
        <Select
          label="节点"
          required
          value={value.agentIds[0] || ""}
          onChange={(e) => {
            const primary = e.target.value;
            const rest = value.agentIds
              .slice(1)
              .filter((id) => id && id !== primary);
            onChange({
              ...value,
              agentIds: primary ? [primary, ...rest] : rest,
              connectIp: "",
            });
          }}
        >
          <option value="">选择节点</option>
          {nodes.map((node) => (
            <option key={node.id} value={node.id}>
              {node.name}
              {node.online ? "" : " · 离线"}
            </option>
          ))}
        </Select>
        <Select
          label="协议"
          value={value.protocol}
          onChange={(e) => onChange({ ...value, protocol: e.target.value })}
        >
          <option value="tcp">TCP</option>
          <option value="tls">TLS（验证节点证书）</option>
        </Select>
        <Select
          label="负载策略"
          value={value.strategy}
          onChange={(e) => onChange({ ...value, strategy: e.target.value })}
        >
          <option value="round">轮询</option>
          <option value="rand">随机</option>
          <option value="fifo">主备顺序</option>
        </Select>
      </div>
      <Select
        label="连接 IP"
        value={value.connectIp}
        onChange={(e) => onChange({ ...value, connectIp: e.target.value })}
      >
        <option value="">默认连接 IP（按地址偏好）</option>
        {common.map((ip) => (
          <option key={ip} value={ip}>
            {ip}
          </option>
        ))}
      </Select>
      <small className="muted">
        只可选择节点已登记的公网地址；候选池使用所有已选节点共有的地址。
      </small>
      <details className="mt16">
        <summary>
          候选节点池（已选 {value.agentIds.length} 个，最多 8 个）
        </summary>
        <div className="grid2 mt16">
          {nodes.map((node) => (
            <Check
              key={node.id}
              label={node.name}
              checked={value.agentIds.includes(node.id)}
              disabled={
                !value.agentIds.includes(node.id) && value.agentIds.length >= 8
              }
              onChange={(e) =>
                onChange({
                  ...value,
                  agentIds: e.target.checked
                    ? [...value.agentIds, node.id]
                    : value.agentIds.filter((id) => id !== node.id),
                  connectIp: "",
                })
              }
            />
          ))}
        </div>
      </details>
    </>
  );
}

export function RouteBuilder() {
  const { data, error, loading, reload } = useData("/api/admin/routes");
  const { data: nodeData, error: nodeError } = useData(
    "/api/admin/relay-agents",
  );
  const nodes = array(nodeData, "agents");
  const routes = array(data, "routes");
  // New rules on a route open UDP only when every node on it supports it.
  const routeUDP = (route: RecordData) =>
    [
      route.entryAgentId,
      ...(route.hops || []).flatMap((hop: RecordData) => hop.agentIds || []),
      ...(route.exit?.agentIds || []),
    ].every((id) =>
      nodes
        .find((node) => node.id === id)
        ?.capabilities?.includes("udp_forward_v1"),
    );
  const [editing, setEditing] = useState<RecordData | null>(null);
  const [migrateFrom, setMigrateFrom] = useState<RecordData | null>(null);
  const [askImpact, impactDialog] = useImpactConfirm("确认线路变更影响");
  const [message, setMessage] = useState("");
  const [orderedIds, setOrderedIds] = useState<string[] | null>(null);
  const [reordering, setReordering] = useState(false);
  const [search, setSearch] = useState(() => peekPageFilter("routes")?.q || "");
  useEffect(() => {
    clearPageFilter("routes");
  }, []);
  useEffect(() => {
    setOrderedIds(null);
  }, [data]);
  const orderedRoutesList = orderedIds
    ? [
        ...orderedIds
          .map((id) => routes.find((r) => String(r.id) === id))
          .filter((r): r is RecordData => Boolean(r)),
        ...routes.filter((r) => !orderedIds.includes(String(r.id))),
      ]
    : routes;
  const nodeName = (id: string) =>
    nodes.find((node) => node.id === id)?.name || "节点不可用";
  const filteredRoutes = orderedRoutesList.filter((r) => {
    const q = search.trim().toLowerCase();
    if (!q) return true;
    const chainNames = [
      nodeName(r.entryAgentId),
      ...(r.hops || []).flatMap((h: RecordData) =>
        (h.agentIds || []).map(nodeName),
      ),
      ...(r.exit?.agentIds || []).map(nodeName),
    ].join(" ");
    return `${r.name} ${r.id} ${chainNames}`.toLowerCase().includes(q);
  });
  const canDragReorder = !search.trim() && !reordering;
  async function handleReorder(fromIndex: number, toIndex: number) {
    if (!canDragReorder || fromIndex === toIndex) return;
    const next = filteredRoutes.slice();
    const [moved] = next.splice(fromIndex, 1);
    next.splice(toIndex, 0, moved);
    const ids = next.map((r) => String(r.id));
    setOrderedIds(ids);
    setReordering(true);
    setMessage("");
    try {
      await post("/api/admin/routes/order", { ids }, "PUT");
      reload();
    } catch (e) {
      setOrderedIds(null);
      setMessage((e as Error).message);
    } finally {
      setReordering(false);
    }
  }
  function open(route?: RecordData) {
    setEditing(
      route
        ? {
            ...structuredClone(route),
            originalTrafficMode: route.trafficMode,
            addressPreference: route.addressPreference || "auto",
            hops: Array.isArray(route.hops)
              ? route.hops.map((hop: Stage) => normalizeStage(hop))
              : [],
            exit: normalizeStage(route.exit),
            entryAddressesText: route.entryAuto
              ? ""
              : (
                  route.entryAddresses ||
                  (route.entryAddress ? [route.entryAddress] : [])
                ).join("\n"),
            allowAnyFrontSource: !!route.allowAnyFrontSource,
            allowAnyHopSource: !!route.allowAnyHopSource,
            multiplierText: String(
              (route.trafficMultiplierPermille || 1000) / 1000,
            ),
            lineDraft: lineInfoDraft(route.lineInfo),
            graceHours: 48,
            applyBillingToExisting: false,
            parallelProtocol: false,
            cancelPendingMigration: false,
          }
        : {
            name: "",
            lineDraft: lineInfoDraft(),
            type: "port_forward",
            trafficMode: "both",
            multiplierText: "1",
            entryAddressesText: "",
            allowAnyFrontSource: false,
            allowAnyHopSource: false,
            addressPreference: "auto",
            entryAgentId: "",
            hops: [],
            exit: newStage(),
            requireFront: false,
            enabled: true,
            rateMbps: 100000,
            level: 1,
          },
    );
  }
  function parseBillingMultiplier(text: string): number | null {
    if (!/^\d+(\.\d{1,3})?$/.test(text)) return null;
    const multiplier = Math.round(Number(text) * 1000);
    if (multiplier < 1 || multiplier > 100000) return null;
    return multiplier;
  }
  function billingState(draft: RecordData) {
    const multiplier = parseBillingMultiplier(draft.multiplierText);
    const originalMultiplier = draft.trafficMultiplierPermille || 1000;
    if (multiplier === null) {
      return { valid: false, changed: false, restoredToOriginal: false };
    }
    const changed =
      draft.trafficMode !== draft.originalTrafficMode ||
      multiplier !== originalMultiplier;
    return { valid: true, changed, restoredToOriginal: !changed };
  }
  const change = (patch: RecordData) =>
    setEditing((current) => {
      if (!current) return current;
      const next = { ...current, ...patch };
      if (patch.type === "tunnel") {
        next.hops = Array.isArray(next.hops)
          ? next.hops.map((hop: Stage) => normalizeStage(hop))
          : [];
        next.exit = normalizeStage(next.exit);
        next.addressPreference = next.addressPreference || "auto";
      }
      if (billingState(next).restoredToOriginal) {
        next.applyBillingToExisting = false;
      }
      return next;
    });
  function applyPreset(preset: "direct" | "ix_port" | "ix_tunnel") {
    if (preset === "direct") {
      change({
        type: "port_forward",
        addressPreference: "auto",
        requireFront: false,
        allowAnyFrontSource: false,
        allowAnyHopSource: false,
        enabled: true,
      });
    } else if (preset === "ix_port") {
      change({
        type: "port_forward",
        addressPreference: "ipv4",
        requireFront: true,
        allowAnyFrontSource: true,
        allowAnyHopSource: false,
        enabled: true,
      });
    } else {
      change({
        type: "tunnel",
        addressPreference: "ipv4",
        requireFront: true,
        allowAnyFrontSource: true,
        allowAnyHopSource: true,
        enabled: true,
      });
    }
  }
  function moveHop(index: number, offset: number) {
    if (!editing) return;
    const hops = [...editing.hops];
    [hops[index], hops[index + offset]] = [hops[index + offset], hops[index]];
    change({ hops });
  }
  function renderChainCell(route: RecordData) {
    const entryLabel = nodeName(route.entryAgentId);
    const isTunnel = route.type === "tunnel";
    const hopsList: string[] = (route.hops || []).map((h: RecordData) =>
      (h.agentIds || []).map(nodeName).join("/"),
    );
    const exitLabel = (route.exit?.agentIds || []).map(nodeName).join("/");
    return (
      <div>
        <div className="actions">
          {route.requireFront && <Badge>自备前置</Badge>}
          <Badge tone={isTunnel ? "" : "orange"}>
            {entryLabel}
            {!isTunnel ? "（计费点）" : ""}
          </Badge>
          {isTunnel &&
            hopsList.map((hl, i) => (
              <Badge key={i}>→ {hl || `第${i + 1}跳`}</Badge>
            ))}
          {isTunnel && (
            <Badge tone="orange">→ {exitLabel || "出口"}（计费点）</Badge>
          )}
        </div>
        <div className="actions mt8">
          {routeUDP(route) && <Badge tone="green">支持 UDP</Badge>}
          {route.allowAnyFrontSource && (
            <Badge tone="orange">前置不限源 IP</Badge>
          )}
          {isTunnel && route.allowAnyHopSource && (
            <Badge tone="orange">跳间不限源 IP</Badge>
          )}
          {Number(route.legacyEntryBillingRuleCount) > 0 && (
            <Badge tone="red">
              {route.legacyEntryBillingRuleCount} 条旧入口计费规则
            </Badge>
          )}
        </div>
      </div>
    );
  }
  return (
    <>
      <Header
        title="隧道管理"
        sub="先新增节点，再创建端口中转或多级隧道；支持桌面端拖动手柄或上下按钮调整顺序。"
      >
        <Button primary onClick={() => open()} disabled={!nodes.length}>
          <Plus size={16} />
          新增隧道
        </Button>
      </Header>
      <ErrorNotice error={error || nodeError || message} />
      {message && (
        <a className="btn mt16" href="#rules">
          管理关联用户中转（可按线路筛选）
        </a>
      )}
      {nodeData && !nodes.length && !nodeError && (
        <Notice>请先在“节点”中新增中转节点并安装 Agent。</Notice>
      )}
      {routes.length > 0 && (
        <div className="filterbar mt16">
          <input
            type="search"
            aria-label="搜索隧道"
            placeholder="搜索隧道名称或关联节点…"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          {search && (
            <Button className="small" onClick={() => setSearch("")}>
              清除筛选
            </Button>
          )}
        </div>
      )}
      <div className="card flush mt16">
        <Table
          loading={loading}
          error={error}
          rowKeys={filteredRoutes.map((r) => String(r.id))}
          onReorder={(from, to) => void handleReorder(from, to)}
          dragDisabled={!canDragReorder}
          headers={[
            "隧道",
            "权益等级",
            "类型",
            "入口节点",
            "中转链",
            "流量计算",
            "状态",
            "操作",
          ]}
          rows={filteredRoutes.map((route, index) => [
            <div>
              <span className="drag-name">
                <DragHandle
                  disabled={!canDragReorder || filteredRoutes.length < 2}
                />
                <span>{route.name}</span>
              </span>
              <LineInfoSummary info={route.lineInfo} />
            </div>,
            <Badge>L{Math.max(1, Number(route.level) || 1)}</Badge>,
            route.type === "port_forward" ? "端口中转" : "隧道中转",
            nodeName(route.entryAgentId),
            renderChainCell(route),
            `${modes[route.trafficMode] || modes.both} × ${(route.trafficMultiplierPermille || 1000) / 1000}`,
            <Badge tone={route.enabled && route.online ? "green" : "orange"}>
              {!route.enabled
                ? "未启用"
                : route.online
                  ? "节点在线"
                  : route.availability === "partial"
                    ? "部分节点可连接"
                    : "节点不可连接"}
              {route.admissionsClosed ? " · 不接纳新配置" : ""}
            </Badge>,
            <div className="actions">
              <Button
                aria-label={`上移 ${route.name}`}
                title="上移"
                disabled={index === 0 || !!search.trim()}
                onClick={async () => {
                  try {
                    await post(`/api/admin/routes/${route.id}/move`, {
                      direction: "up",
                    });
                    setMessage("");
                    reload();
                  } catch (e) {
                    setMessage((e as Error).message);
                  }
                }}
              >
                <ArrowUp size={15} />
              </Button>
              <Button
                aria-label={`下移 ${route.name}`}
                title="下移"
                disabled={
                  index === filteredRoutes.length - 1 || !!search.trim()
                }
                onClick={async () => {
                  try {
                    await post(`/api/admin/routes/${route.id}/move`, {
                      direction: "down",
                    });
                    setMessage("");
                    reload();
                  } catch (e) {
                    setMessage((e as Error).message);
                  }
                }}
              >
                <ArrowDown size={15} />
              </Button>
              <Button onClick={() => open(route)}>编辑</Button>
              <Button onClick={() => setMigrateFrom(route)}>迁移规则</Button>
              <Button
                className="danger"
                onClick={async () => {
                  if (
                    !confirm(
                      `下线隧道“${route.name}”？将先停止接纳新配置，再请求撤销全部客户中转。节点确认停止后才释放端口；此操作会影响现有连接。`,
                    )
                  )
                    return;
                  try {
                    await post(`/api/admin/routes/${route.id}/purge-rules`, {
                      confirm: true,
                      closeAdmissions: true,
                    });
                    reload();
                    setMessage("");
                  } catch (e) {
                    setMessage((e as Error).message);
                  }
                }}
              >
                下线并撤销全部配置
              </Button>
              <Button
                onClick={async () => {
                  if (
                    !confirm("删除此隧道？仍有关联用户规则时服务端会阻止删除。")
                  )
                    return;
                  try {
                    await api(`/api/admin/routes/${route.id}`, {
                      method: "DELETE",
                    });
                    reload();
                    setMessage("");
                  } catch (e) {
                    setMessage((e as Error).message);
                  }
                }}
              >
                删除
              </Button>
            </div>,
          ])}
        />
      </div>
      {editing && (
        <Modal
          title={editing.id ? `编辑隧道 · ${editing.name}` : "新增隧道"}
          onClose={() => setEditing(null)}
        >
          <p className="muted">
            {editing.id
              ? "所有设置均可在线修改，无需删除客户规则：保存前会预览对运行中规则的影响，拓扑与入口变更按先建后拆迁移，确认后生效。"
              : "新建隧道默认开启运行；可使用下方一键场景预设快速配置。"}
          </p>
          <div className="preset-bar mt16" role="group" aria-label="一键场景预设">
            <span className="muted">一键场景预设：</span>
            <Button className="small" onClick={() => applyPreset("direct")}>
              普通公网单跳
            </Button>
            <Button className="small" onClick={() => applyPreset("ix_port")}>
              IX 端口中转
            </Button>
            <Button
              className="small soft"
              onClick={() => applyPreset("ix_tunnel")}
            >
              IX 动态 NAT 多级隧道
            </Button>
          </div>
          <div className="topo-bar mb16" aria-label="实时链路拓扑预览">
            {editing.requireFront && (
              <>
                <Badge>客户前置机</Badge>
                <span className="topo-arrow">→</span>
              </>
            )}
            <Badge tone={editing.type === "port_forward" ? "orange" : "green"}>
              {editing.entryAgentId ? nodeName(editing.entryAgentId) : "未选入口"}
              {editing.type === "port_forward"
                ? "（入口·计费点）"
                : editing.requireFront
                  ? editing.allowAnyFrontSource
                    ? "（入口不限源）"
                    : "（入口限前置 IP）"
                  : "（直连入口）"}
            </Badge>
            {editing.type === "tunnel" &&
              (editing.hops || []).map((hop: Stage, idx: number) => (
                <span key={idx} className="flex gap8">
                  <span className="topo-arrow">→</span>
                  <Badge>
                    {hop.agentIds.length
                      ? hop.agentIds.map(nodeName).join("/")
                      : `第 ${idx + 1} 跳`}
                    （{editing.allowAnyHopSource ? "不限源" : "限上一跳 IP"}）
                  </Badge>
                </span>
              ))}
            {editing.type === "tunnel" && (
              <>
                <span className="topo-arrow">→</span>
                <Badge tone="orange">
                  {editing.exit?.agentIds?.length
                    ? editing.exit.agentIds.map(nodeName).join("/")
                    : "未选出口"}
                  （出口·计费点 /{" "}
                  {editing.allowAnyHopSource ? "不限源" : "限上一跳 IP"}）
                </Badge>
              </>
            )}
            <span className="topo-arrow">→</span>
            <Badge>客户 MSBOOST</Badge>
          </div>
          {crossFamilyWarnings(editing, nodes).map((warn, idx) => (
            <div className="mb16" key={idx}>
              <Notice tone="red">{warn}</Notice>
            </div>
          ))}
          <AsyncForm
            label={editing.id ? "保存隧道" : "创建隧道"}
            onSubmit={async () => {
              if (!/^\d+(\.\d{1,3})?$/.test(editing.multiplierText))
                throw new Error("流量倍率最多三位小数");
              const multiplier = parseBillingMultiplier(editing.multiplierText);
              if (multiplier === null)
                throw new Error("流量倍率须为 0.001–100");
              const payload = {
                name: editing.name,
                lineInfo: lineInfoPayload(editing.lineDraft),
                type: editing.type,
                trafficMode: editing.trafficMode,
                trafficMultiplierPermille: multiplier,
                entryAgentId: editing.entryAgentId,
                entryAddresses: editing.entryAddressesText
                  .split(/\r?\n/)
                  .map((v: string) => v.trim())
                  .filter(Boolean),
                addressPreference: editing.addressPreference,
                hops:
                  editing.type === "tunnel"
                    ? (editing.hops || []).map((hop: Stage) =>
                        normalizeStage(hop),
                      )
                    : [],
                exit:
                  editing.type === "tunnel"
                    ? normalizeStage(editing.exit)
                    : { agentIds: [] },
                requireFront: editing.requireFront,
                allowAnyFrontSource: !!editing.allowAnyFrontSource,
                allowAnyHopSource:
                  editing.type === "tunnel" ? !!editing.allowAnyHopSource : false,
                enabled: editing.enabled,
                admissionsClosed: !!editing.admissionsClosed,
                rateMbps: Number(editing.rateMbps),
                level: Math.max(1, Math.min(3, Number(editing.level) || 1)),
              };
              if (editing.id) {
                const grace = Number(editing.graceHours);
                if (!Number.isInteger(grace) || grace < 0 || grace > 72)
                  throw new Error("旧入口过渡时长须为 0–72 小时");
                await saveWithPreview(
                  `/api/admin/routes/${editing.id}/preview-save`,
                  `/api/admin/routes/${editing.id}`,
                  {
                    ...payload,
                    graceHours: grace,
                    applyBillingToExisting:
                      billingState(editing).changed &&
                      !!editing.applyBillingToExisting,
                    parallelProtocol: !!editing.parallelProtocol,
                    cancelPendingMigration: !!editing.cancelPendingMigration,
                  },
                  askImpact,
                );
              } else {
                await post("/api/admin/routes", payload, "POST");
              }
              setEditing(null);
              reload();
            }}
          >
            <Field
              className="mt16"
              label="隧道名称"
              value={editing.name}
              onChange={(e) => change({ name: e.target.value })}
              required
              maxLength={100}
            />
            <LineInfoEditor
              value={editing.lineDraft}
              onChange={(lineDraft) => change({ lineDraft })}
            />
            <Select
              label="权益等级"
              value={Math.max(1, Number(editing.level) || 1)}
              onChange={(e) => change({ level: Number(e.target.value) })}
            >
              <option value={1}>L1</option>
              <option value={2}>L2</option>
              <option value={3}>L3</option>
            </Select>
            <Select
              label="隧道类型"
              value={editing.type}
              onChange={(e) => change({ type: e.target.value })}
            >
              <option value="port_forward">端口中转</option>
              <option value="tunnel">隧道中转（多级转跳）</option>
            </Select>
            <div className="form-grid">
              <Select
                label="流量计算"
                value={editing.trafficMode}
                onChange={(e) => change({ trafficMode: e.target.value })}
              >
                {Object.entries(modes).map(([value, text]) => (
                  <option key={value} value={value}>
                    {text}
                  </option>
                ))}
              </Select>
              <Field
                label="流量倍率"
                type="number"
                min="0.001"
                max="100"
                step="0.001"
                required
                value={editing.multiplierText}
                onChange={(e) => change({ multiplierText: e.target.value })}
              />
            </div>
            <label className="field">
              <span>入口 IP</span>
              <textarea
                rows={3}
                placeholder="留空自动使用入口节点地址；手动填写时每行一个公网 IP 或域名"
                value={editing.entryAddressesText}
                onChange={(e) => change({ entryAddressesText: e.target.value })}
              />
              <small>
                客户端配置只使用一个入口，按地址偏好选择。此处仅管理员可见。
              </small>
            </label>
            {editing.type === "tunnel" && (
              <Select
                label="隧道连接地址偏好"
                value={editing.addressPreference}
                onChange={(e) => change({ addressPreference: e.target.value })}
              >
                <option value="auto">自动选择</option>
                <option value="ipv4">优先 IPv4（需节点登记 IPv4）</option>
                <option value="ipv6">优先 IPv6（需节点登记 IPv6）</option>
              </Select>
            )}
            <section className="card mt16">
              <h3>入口配置</h3>
              <div className="mt16">
                <Select
                  label="入口节点"
                  required
                  value={editing.entryAgentId}
                  onChange={(e) => change({ entryAgentId: e.target.value })}
                >
                  <option value="">选择入口节点</option>
                  {nodes.map((node) => (
                    <option key={node.id} value={node.id}>
                      {node.name}
                      {node.online ? "" : " · 离线"}
                    </option>
                  ))}
                </Select>
              </div>
            </section>
            {editing.type === "tunnel" && (
              <>
                <section className="mt24">
                  <div className="between">
                    <h3>中转链配置</h3>
                    <Button
                      disabled={editing.hops.length >= 8}
                      onClick={() =>
                        change({ hops: [...editing.hops, newStage()] })
                      }
                    >
                      <Plus size={16} />
                      添加一跳
                    </Button>
                  </div>
                  {!editing.hops.length && (
                    <Empty>尚未添加中间跳，将由入口直接连接出口。</Empty>
                  )}
                  {editing.hops.map((hop: Stage, index: number) => (
                    <div key={index} className="card mt16">
                      <div className="between">
                        <h3>第 {index + 1} 跳</h3>
                        <div className="actions">
                          <Button
                            aria-label={`上移第${index + 1}跳`}
                            disabled={index === 0}
                            onClick={() => moveHop(index, -1)}
                          >
                            <ArrowUp size={16} />
                          </Button>
                          <Button
                            aria-label={`下移第${index + 1}跳`}
                            disabled={index === editing.hops.length - 1}
                            onClick={() => moveHop(index, 1)}
                          >
                            <ArrowDown size={16} />
                          </Button>
                          <Button
                            aria-label={`删除第${index + 1}跳`}
                            onClick={() =>
                              change({
                                hops: editing.hops.filter(
                                  (_: Stage, i: number) => i !== index,
                                ),
                              })
                            }
                          >
                            <X size={16} />
                          </Button>
                        </div>
                      </div>
                      <div className="mt16">
                        <StageFields
                          value={hop}
                          nodes={nodes}
                          onChange={(stage) =>
                            change({
                              hops: editing.hops.map((old: Stage, i: number) =>
                                i === index ? stage : old,
                              ),
                            })
                          }
                        />
                      </div>
                    </div>
                  ))}
                </section>
                <section className="card mt24">
                  <h3>出口配置</h3>
                  <div className="mt16">
                    <StageFields
                      value={editing.exit}
                      nodes={nodes}
                      onChange={(exit) => change({ exit })}
                    />
                  </div>
                </section>
              </>
            )}
            <section className="card mt24">
              <h3>速率与访问设置</h3>
              <div className="mt16">
                <Field
                  label="每端口速率上限（Mbps）"
                  type="number"
                  min={1}
                  max={100000}
                  required
                  value={editing.rateMbps}
                  onChange={(e) => change({ rateMbps: e.target.value })}
                  hint="这是线路上限，不代表用户速率。实际每条规则取用户限速与此上限的较小值，上下行分别限速，不是账号共享带宽。"
                />
                <Check
                  checked={editing.requireFront}
                  onChange={(e) => change({ requireFront: e.target.checked })}
                  label="此隧道要求客户使用自备前置机（仅隧道级）"
                />
                <Check
                  className="mt16"
                  checked={!!editing.allowAnyFrontSource}
                  onChange={(e) =>
                    change({ allowAnyFrontSource: e.target.checked })
                  }
                  label="前置模式不限制入口源 IP（适用于 IX/NAT 网关改写来源 IP 的线路）"
                />
                <div className="mt8">
                  <small className="muted">
                    开启后，使用自备前置的规则在本线路入口放行任意来源
                    IP（中间跳和出口由下方跳间开关决定）；关闭后恢复仅放行各前置机登记的
                    IP。更改会同步到本线路已有的前置规则，应用时入口连接可能短暂中断。
                  </small>
                </div>
                {editing.type === "tunnel" && (
                  <>
                    <Check
                      className="mt16"
                      checked={!!editing.allowAnyHopSource}
                      onChange={(e) =>
                        change({ allowAnyHopSource: e.target.checked })
                      }
                      label="跳间不限制下游源 IP（适用于多出口 IP 轮询/动态 NAT 专线，由出口统一计费）"
                    />
                    <div className="mt8">
                      <small className="muted">
                        开启后，中间跳和出口不再校验上一跳源
                        IP，以兼容多 IP 轮询或动态 NAT
                        出口池；新规则由出口统一计费，不会绕过流量计量。更改会同步到本隧道已有规则，应用时下游连接可能短暂中断；升级前按入口计费的历史多跳规则需先清理重建。
                      </small>
                    </div>
                  </>
                )}
              </div>
            </section>
            <Check
              className="mt16"
              checked={editing.enabled}
              onChange={(e) => change({ enabled: e.target.checked })}
              label="运行隧道（关闭会请求停止现有中转）"
            />
            <Check
              className="mt16"
              checked={!!editing.admissionsClosed}
              onChange={(e) => change({ admissionsClosed: e.target.checked })}
              label="停止接纳新配置（已有中转与续权益不受影响）"
            />
            {editing.id && (
              <section className="card mt24">
                <h3>在线变更选项</h3>
                <div className="mt16">
                  <Field
                    label="旧入口过渡时长（小时）"
                    type="number"
                    min={0}
                    max={72}
                    step={1}
                    required
                    value={editing.graceHours}
                    onChange={(e) => change({ graceHours: e.target.value })}
                    hint="更换入口节点或入口地址时，旧入口继续服务的时长（0–72，默认 48），期间新旧配置都能连接；0 表示切换后立即停用旧入口。"
                  />
                  <Check
                    className="mt16"
                    disabled={!billingState(editing).changed}
                    checked={
                      billingState(editing).changed &&
                      !!editing.applyBillingToExisting
                    }
                    onChange={(e) =>
                      change({ applyBillingToExisting: e.target.checked })
                    }
                    label={
                      billingState(editing).changed
                        ? "同步更新已有规则计费（流量计算方式与倍率变更对存量规则生效，不断流）"
                        : "同步更新已有规则计费（仅在本次修改流量计算方式或倍率后可选）"
                    }
                  />
                  {editing.type === "tunnel" && (
                    <Check
                      className="mt16"
                      checked={!!editing.parallelProtocol}
                      onChange={(e) =>
                        change({ parallelProtocol: e.target.checked })
                      }
                      label="跳间 TLS/TCP 协议变更走并行切换（下游先在新端口按新协议准备好，避开协议不一致的中断窗口，切流时短时重连；不勾选则原地切换，上下游先后应用期间短时中断）"
                    />
                  )}
                  <Check
                    className="mt16"
                    checked={!!editing.cancelPendingMigration}
                    onChange={(e) =>
                      change({ cancelPendingMigration: e.target.checked })
                    }
                    label="取代尚未切流的进行中切换（不勾选时，有切换进行中的规则会阻止保存）"
                  />
                </div>
              </section>
            )}
            <Notice tone="orange">
              只有真实节点心跳与监听 ACK 才会激活中转。TLS
              仅用于节点之间；不改变客户 MSBOOST
              目标认证。名称和接纳开关不影响现有连接；拓扑、协议、入口与计费变更会先预览影响，确认后在线迁移，需要用户重新下载配置的变更会在预览中标明。
            </Notice>
          </AsyncForm>
        </Modal>
      )}
      {impactDialog}
      {migrateFrom && (
        <MigrateRulesModal
          supportsUDP={routeUDP}
          checksOff={data?.verifyMode === "off"}
          source={migrateFrom}
          routes={routes}
          onClose={() => {
            setMigrateFrom(null);
            reload();
          }}
        />
      )}
    </>
  );
}

const migrateReasons: Record<string, string> = {
  upstream_migrating: "上一批次的旧规则尚未完成撤销归档",
  already_migrating: "已在迁移中",
  front_not_supported_in_batch: "带自备前置机，需用户在新线路自行重建",
  not_running: "未在运行",
  paused: "规则已暂停",
  migration_in_progress: "正在切换节点，稍后再试",
  recovery_required: "正在恢复核对",
  not_entitled: "用户套餐已失效",
  level_insufficient: "用户等级不足以使用目标线路",
  target_exists: "用户在目标线路已有规则",
};

type MigrateItem = { ruleId: string; targetRuleId?: string; reason?: string };
type MigrateReport = {
  migrationId: string;
  accepted: MigrateItem[];
  ready: MigrateItem[];
  completed: MigrateItem[];
  skipped: MigrateItem[];
  failed: MigrateItem[];
};

function newMigrationID() {
  return typeof crypto !== "undefined" && "randomUUID" in crypto
    ? crypto.randomUUID()
    : `m-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

// MigrateRulesModal moves a route's rules to another route in two phases:
// the target rule is built first, and the old one keeps serving until the
// member switches to the new configuration or the grace period ends.
function MigrateRulesModal({
  supportsUDP,
  checksOff,
  source,
  routes,
  onClose,
}: {
  supportsUDP: (route: RecordData) => boolean;
  checksOff: boolean;
  source: RecordData;
  routes: RecordData[];
  onClose: () => void;
}) {
  // Retain the key on retries, including after an uncertain network result.
  const [migrationId, setMigrationId] = useState(newMigrationID);
  const [submitting, setSubmitting] = useState(false);
  const [target, setTarget] = useState("");
  const [graceHours, setGraceHours] = useState("48");
  const [report, setReport] = useState<MigrateReport | null>(null);
  function resetBatch() {
    setMigrationId(newMigrationID());
    setReport(null);
  }
  const targets = routes.filter((route) => route.id !== source.id);
  const destination = targets.find((route) => route.id === target);
  const tcpOnly = destination && (checksOff || !supportsUDP(destination));
  const { data: preview, loading, error } = useData(
    tcpOnly && !report ? "/api/admin/user-rules" : null,
  );
  const udpRules = array(preview, "rules").filter(
    (r) => r.routeId === source.id && r.udp === "on" &&
      !r.hasFront && !r.migratedToRuleId &&
      !["paused", "revoking", "failed", "awaiting_front"].includes(r.state),
  );
  const list = (items: MigrateItem[] | undefined, label: string) =>
    items && items.length > 0 ? (
      <div className="mt8">
        <b>
          {label}：{items.length} 条
        </b>
        <ul className="impact-counts">
          {items.slice(0, 50).map((item) => (
            <li key={item.ruleId}>
              <span className="mono">{item.ruleId}</span>
              {item.reason
                ? `：${migrateReasons[item.reason] || item.reason}`
                : ""}
            </li>
          ))}
        </ul>
      </div>
    ) : null;
  return (
    <Modal title={`迁移规则 · ${source.name}`} onClose={onClose}>
      <p className="muted">
        为此线路上的每条规则在目标线路建一条新规则，沿用原规则的目标与凭据，用户无需重新上传配置。新规则就绪后用户下载新配置；开启强制目标校验时，新规则通过校验后才算就绪（已豁免校验的规则保留豁免）。旧规则从新配置就绪起继续服务过渡时长后自动停用，用户也可提前确认停用。带自备前置机的规则不参与批量迁移。UDP 不随迁移直接开启。目标节点需全部支持 UDP，且目标规则须通过校验。豁免期间仅提供 TCP，管理员可取消豁免后重新校验。
      </p>
      <AsyncForm
        resetKey={migrationId}
        label={report ? "刷新当前批次进度" : "开始迁移"}
        onSubmit={async () => {
          const grace = Number(graceHours);
          if (!Number.isInteger(grace) || grace < 0 || grace > 72)
            throw new Error("过渡时长须为 0–72 小时");
          if (!target) throw new Error("请选择目标线路");
          setSubmitting(true);
          try {
            setReport(
              await post<MigrateReport>(
                `/api/admin/routes/${source.id}/migrate-rules`,
                { targetRouteId: target, migrationId, graceHours: grace },
              ),
            );
          } finally {
            setSubmitting(false);
          }
        }}
      >
        <Select
          label="目标线路"
          required
          value={target}
          disabled={submitting}
          onChange={(e) => {
            setTarget(e.target.value);
            resetBatch();
          }}
        >
          <option value="">选择目标线路</option>
          {targets.map((route) => (
            <option key={route.id} value={route.id}>
              {route.name}
              {route.enabled ? "" : " · 未启用"}
              {route.admissionsClosed ? " · 不接纳新配置" : ""}
            </option>
          ))}
        </Select>
        {tcpOnly && !report && (
          <Notice tone="orange">
            {checksOff ? "目标校验已关闭" : "目标节点未全部支持 UDP"}，迁移后仅提供 TCP。
            {error ? "无法读取受影响规则，请先核对。" : loading ? "正在核对受影响规则…" :
              udpRules.length > 0 && (
                <div>已开启 UDP 的候选规则共 {udpRules.length} 条（以实际迁移结果为准）
                  <ul>{udpRules.map((r) => <li key={r.id}>{r.id}</li>)}</ul>
                </div>
              )}
          </Notice>
        )}
        <Field
          label="旧规则过渡时长（小时）"
          type="number"
          min={0}
          max={72}
          step={1}
          required
          value={graceHours}
          disabled={submitting}
          onChange={(e) => {
            setGraceHours(e.target.value);
            resetBatch();
          }}
          hint="从新配置可下载起计算，0–72，默认 48。"
        />
        <small className="muted">
          批次号 <span className="mono">{migrationId}</span>
        </small>
        {report && (
          <div className="mt16">
            <Button disabled={submitting} onClick={resetBatch}>
              重新发起新批次
            </Button>
            {list(report.accepted, "已建新规则，等待就绪")}
            {list(report.ready, "新配置已就绪，等待用户切换")}
            {list(report.completed, "已完成")}
            {list(report.skipped, "跳过")}
            {list(report.failed, "失败")}
            {!report.accepted.length &&
              !report.ready.length &&
              !report.completed.length &&
              !report.skipped.length &&
              !report.failed.length && (
                <Notice>此线路没有可迁移的规则。</Notice>
              )}
          </div>
        )}
      </AsyncForm>
    </Modal>
  );
}
