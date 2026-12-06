import { useState } from "react";
import { post, RecordData } from "./api";
import { Badge, ConfirmModal, Notice } from "./ui";

// What saving a route or node edit does to the rules running on it, as the
// server's preview reports it (relay_route_change.go).
export type ChangeImpact = {
  impactLevel: string;
  affectedRuleCount: number;
  frontedRuleCount: number;
  pausedByPolicyCount: number;
  inPlaceRuleCount: number;
  migratingRuleCount: number;
  redownloadRuleCount: number;
  frontRedeployRuleCount: number;
  billingRuleCount: number;
  maxReconnects: number;
  retiringOfflineNodes: string[];
  estimatedSeconds: number;
  nodeCapacity: {
    agentId: string;
    name: string;
    used: number;
    planned: number;
    limit: number;
    level: string;
  }[];
  warnings: string[];
  blockers: string[];
  requiresConfirm: boolean;
  previewFingerprint: string;
};

const levels: Record<string, [string, string]> = {
  none: ["不影响运行中的规则", "green"],
  metadata: ["仅更新计费，不断流", "green"],
  reconnect: ["原地更新，短时重连", "orange"],
  migration: ["切换节点（先建后拆）", "orange"],
  redownload: ["用户需重新下载配置", "red"],
  pause: ["部分规则将被暂停", "red"],
  blocked: ["无法保存", "red"],
};

export function ImpactSummary({ impact }: { impact: ChangeImpact }) {
  const [label, tone] = levels[impact.impactLevel] || [impact.impactLevel, ""];
  const counts: [number, string][] = [
    [impact.affectedRuleCount, "条规则受影响"],
    [impact.inPlaceRuleCount, "条原地更新"],
    [impact.migratingRuleCount, "条切换节点"],
    [impact.redownloadRuleCount, "条需用户重新下载配置"],
    [impact.frontRedeployRuleCount, "条需用户更新自备前置机"],
    [impact.billingRuleCount, "条同步更新计费"],
    [impact.pausedByPolicyCount, "条将被暂停"],
  ];
  const tight = (impact.nodeCapacity || []).filter((n) => n.level !== "ok");
  return (
    <div className="impact-summary">
      <p>
        <Badge tone={tone}>{label}</Badge>
        {impact.estimatedSeconds > 0 && (
          <span className="muted">
            {" "}
            预计约 {impact.estimatedSeconds} 秒完成
          </span>
        )}
        {impact.maxReconnects > 0 && (
          <span className="muted">
            {" "}
            · 客户端最多短时重连 {impact.maxReconnects} 次
          </span>
        )}
      </p>
      <ul className="impact-counts">
        {counts
          .filter(([n]) => n > 0)
          .map(([n, text]) => (
            <li key={text}>
              {n} {text}
            </li>
          ))}
        {impact.frontedRuleCount > 0 && (
          <li>其中 {impact.frontedRuleCount} 条带客户自备前置机</li>
        )}
      </ul>
      {impact.retiringOfflineNodes?.length > 0 && (
        <Notice tone="orange">
          将退出的离线节点：{impact.retiringOfflineNodes.join("、")}
          。它们恢复连接并确认撤销前，端口保持占用。
        </Notice>
      )}
      {tight.map((n) => (
        <Notice key={n.agentId} tone={n.level === "blocked" ? "red" : "orange"}>
          节点「{n.name}」配置记录 {n.used + n.planned} / {n.limit}
        </Notice>
      ))}
      {(impact.warnings || []).map((w) => (
        <Notice key={w} tone="orange">
          {w}
        </Notice>
      ))}
      {(impact.blockers || []).map((b) => (
        <Notice key={b} tone="red">
          {b}
        </Notice>
      ))}
    </div>
  );
}

type Pending = {
  impact: ChangeImpact;
  resolve: () => void;
  reject: (e: Error) => void;
};

// useImpactConfirm returns ask, which shows an impact and resolves once the
// administrator confirms (rejects when they cancel), and the dialog to render.
export function useImpactConfirm(title: string) {
  const [pending, setPending] = useState<Pending | null>(null);
  const ask = (impact: ChangeImpact) =>
    new Promise<void>((resolve, reject) =>
      setPending({ impact, resolve, reject }),
    );
  const dialog = pending && (
    <ConfirmModal
      title={title}
      message={<ImpactSummary impact={pending.impact} />}
      confirmLabel="确认影响并保存"
      danger={["pause", "redownload"].includes(pending.impact.impactLevel)}
      onConfirm={() => {
        pending.resolve();
        setPending(null);
      }}
      onClose={() => {
        pending.reject(new Error("已取消保存，未做任何更改"));
        setPending(null);
      }}
    />
  );
  return [ask, dialog] as const;
}

// saveWithPreview previews an edit and, when it touches running rules or
// warns, asks before saving it bound to that preview. A save the state
// moved under since the preview is refused by the server.
export async function saveWithPreview(
  previewURL: string,
  saveURL: string,
  payload: RecordData,
  ask: (impact: ChangeImpact) => Promise<void>,
) {
  const impact = await post<ChangeImpact>(previewURL, payload);
  if (impact.blockers?.length) throw new Error(impact.blockers.join("；"));
  const confirm = impact.requiresConfirm || impact.warnings?.length > 0;
  if (confirm) await ask(impact);
  return post(
    saveURL,
    {
      ...payload,
      previewFingerprint: impact.previewFingerprint,
      ...(confirm ? { confirmImpact: true } : {}),
    },
    "PUT",
  );
}
