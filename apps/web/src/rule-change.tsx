import { useState, type ReactNode } from "react";
import { post, RecordData } from "./api";
import { relayNeedsRecovery } from "./relay-status";
import { Badge, Button, Notice, date } from "./ui";

// What a rule shows of the online changes it is going through: a topology
// change, a replaced entry still serving, a front being deployed and a move
// to another route (relay_rule_view.go).

const stageLabels: Record<string, string> = {
  preparing_downstream: "准备新节点段",
  verifying_new_exit: "检查新出口连通",
  cutover: "切流中",
  tightening_acl: "已切流，等待收紧来源白名单",
};

const frontKinds: Record<string, string> = {
  attach: "绑定",
  reprovision: "更新",
};

const hoursLeft = (until: number) =>
  Math.max(1, Math.ceil((until - Date.now()) / 3600000));

// How recently a changed configuration still asks for a fresh download.
const configNoticeMS = 7 * 86400000;

export function RuleChangeBadges({ rule }: { rule: RecordData }) {
  const now = Date.now();
  return (
    <>
      {rule.migrating && (
        <Badge tone={rule.migrationStalled ? "red" : "orange"}>
          {rule.migrationStalled ? "切换停滞" : "节点切换中"}
        </Badge>
      )}
      {rule.graceUntil > now && <Badge tone="orange">双入口过渡中</Badge>}
      {rule.retiringPending > 0 && <Badge>旧节点停止待确认</Badge>}
      {rule.crossMigration && (
        <Badge tone="orange">
          {rule.crossMigration.role === "source" ? "迁出中" : "迁入中"}
        </Badge>
      )}
      {rule.frontOpKind && (
        <Badge tone="orange">
          前置机{frontKinds[rule.frontOpKind] || ""}中
        </Badge>
      )}
    </>
  );
}

function frontNotice(notice: string) {
  if (!notice) return null;
  const [kind, ...rest] = notice.split("_");
  const verb = frontKinds[kind] || "部署";
  switch (rest.join("_")) {
    case "done":
      return (
        <Notice tone="green">
          自备前置机已{verb}
          完成，客户端配置已更新为经前置机连接，请重新下载配置。
        </Notice>
      );
    case "front_failed":
      return (
        <Notice tone="red">
          自备前置机{verb}失败，线路保持原来的设置继续运行，可检查前置机后重试。
        </Notice>
      );
    case "check_customer_vps":
      return (
        <Notice tone="orange">
          自备前置机{verb}
          结果未能确认，线路保持原来的设置继续运行。请检查前置机上是否有残留进程后再重试。
        </Notice>
      );
  }
  return null;
}

// MemberRuleChange is the member's view of a change on one of their routes,
// with the steps that are theirs to take.
export function MemberRuleChange({
  rule,
  routeId,
  onAction,
  onFront,
}: {
  rule: RecordData;
  routeId: string;
  onAction: (fn: () => Promise<unknown>) => Promise<void>;
  onFront: (kind: "attach" | "reprovision") => void;
}) {
  const now = Date.now();
  const cross = rule.crossMigration;
  const finalize = () => {
    if (
      !confirm(
        "确认已改用新线路的配置？旧线路将立即停用，使用旧配置的客户端会断开。",
      )
    )
      return;
    void onAction(() =>
      post(`/api/user/routes/${routeId}/finalize-migration`, {}),
    );
  };
  const notices: ReactNode[] = [];
  if (
    rule.migrating &&
    rule.migrationStage !== "tightening_acl" &&
    rule.migrationBlocksFront !== false
  )
    notices.push(
      <Notice key="migrating">
        线路正在切换节点（先建后拆），当前配置继续可用，无需操作。
      </Notice>,
    );
  // A fronted rule's configuration points at its front: downloading again
  // only helps once the front forwards to the new entry.
  const frontFirst = !!rule.frontReprovisionNeeded;
  const canUpdateFront = memberFrontAction(rule) === "reprovision";
  if (rule.graceUntil > now)
    notices.push(
      <Notice key="grace" tone="orange">
        {frontFirst
          ? canUpdateFront
            ? "线路入口已更换。请先点「更新自备前置机」，部署完成后再重新下载配置。"
            : "线路入口已更换，前置机更新完成后请重新下载配置。"
          : "线路入口已更换，请重新下载配置。"}
        旧入口还会服务约 {hoursLeft(rule.graceUntil)} 小时（至{" "}
        {date(rule.graceUntil)}），之后
        {frontFirst ? "未更新的前置机" : "使用旧配置"}将无法连接。
      </Notice>,
    );
  else if (
    rule.configUpdatedAt > 0 &&
    now - rule.configUpdatedAt < configNoticeMS &&
    !rule.frontOpNotice &&
    !frontFirst
  )
    notices.push(
      <Notice key="updated" tone="orange">
        线路入口已于 {date(rule.configUpdatedAt)}{" "}
        更新。若客户端无法连接，请重新下载配置。
      </Notice>,
    );
  if (frontFirst && canUpdateFront)
    notices.push(
      <Notice key="front-needed" tone="orange">
        <div>
          线路入口已更换，自备前置机需要更新才能继续连接；部署完成后请重新下载配置。
          <div className="mt8">
            <Button className="small" onClick={() => onFront("reprovision")}>
              更新自备前置机
            </Button>
          </div>
        </div>
      </Notice>,
    );
  if (rule.frontOpKind)
    notices.push(
      <Notice key="front-op">
        正在{frontKinds[rule.frontOpKind] || "部署"}自备前置机：
        {rule.frontOpStage === "deploying"
          ? "前置机部署中…"
          : "等待线路入口放行前置机…"}
        完成前线路保持原设置运行。
      </Notice>,
    );
  else if (rule.frontOpNotice)
    notices.push(
      <div key="front-notice">{frontNotice(rule.frontOpNotice)}</div>,
    );
  if (cross) {
    const other = cross.otherRouteName || "新线路";
    if (cross.role === "source" && rule.state === "revoking")
      notices.push(
        <Notice key="cross">已确认切换到「{other}」，此线路正在停用。</Notice>,
      );
    else if (cross.role === "source")
      notices.push(
        <Notice key="cross" tone="orange">
          <div>
            此线路正在迁移到「{other}」。
            {cross.downloadReadyAt > 0 ? (
              <>
                新线路已就绪，请到「{other}」下载新配置并切换；
                {cross.sourceGraceUntil > 0
                  ? `此线路将于 ${date(cross.sourceGraceUntil)} 自动停用。`
                  : "切换后可停用此线路。"}
                <div className="mt8">
                  <Button className="small" onClick={finalize}>
                    我已切换，停用此线路
                  </Button>
                </div>
              </>
            ) : (
              "新线路准备中，就绪后会在这里提示；此线路继续可用。"
            )}
          </div>
        </Notice>,
      );
    else
      notices.push(
        <Notice key="cross" tone="orange">
          <div>
            这是从「{other}」迁移来的新线路。
            {cross.downloadReadyAt > 0 ? (
              <>
                请下载此线路的配置并切换；旧线路
                {cross.sourceGraceUntil > 0
                  ? `将于 ${date(cross.sourceGraceUntil)} 自动停用。`
                  : "在你确认后停用。"}
                <div className="mt8">
                  <Button className="small" onClick={finalize}>
                    我已切换，停用旧线路
                  </Button>
                </div>
              </>
            ) : (
              "新线路准备中，就绪后即可下载配置；旧线路继续可用。"
            )}
          </div>
        </Notice>,
      );
  }
  if (!notices.length) return null;
  return <div className="rule-change stack gap8 mt8">{notices}</div>;
}

// memberFrontAction mirrors the server's checks (relayFrontOpAllowed) to
// decide which front action a route card offers.
export function memberFrontAction(
  rule: RecordData,
): "attach" | "reprovision" | "" {
  if (
    !rule ||
    relayNeedsRecovery(rule) ||
    rule.frontOpKind ||
    (rule.migrating &&
      (rule.migrationBlocksFront ?? rule.migrationStage !== "tightening_acl")) ||
    ["revoking", "failed", "awaiting_front", "paused"].includes(rule.state) ||
    rule.crossMigration?.role === "source"
  )
    return "";
  return rule.hasFront ? "reprovision" : "attach";
}

// AdminRuleChange shows a rule's change to administrators, with the controls
// to cancel, force or end it.
export function AdminRuleChange({
  rule,
  onChanged,
}: {
  rule: RecordData;
  onChanged: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");
  const now = Date.now();
  const cross = rule.crossMigration;
  const stage = rule.migrationStage;
  async function run(action: string, question: string) {
    if (!confirm(question)) return;
    setBusy(true);
    setError("");
    setMessage("");
    try {
      const res = await post<RecordData>(
        `/api/admin/user-rules/${encodeURIComponent(rule.id)}/${action}`,
        {},
      );
      setMessage(res.message || "已提交");
      onChanged();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  const active =
    rule.migrating ||
    rule.graceUntil > now ||
    rule.retiringPending > 0 ||
    cross ||
    rule.frontOpKind ||
    rule.frontReprovisionNeeded;
  if (!active && !message && !error) return null;
  return (
    <section className="card mt16" aria-label="在线变更">
      <div className="between wrap">
        <h3>在线变更</h3>
        <div className="actions">
          <RuleChangeBadges rule={rule} />
        </div>
      </div>
      <div className="stack gap8 mt8">
        {rule.migrating && (
          <Notice tone={rule.migrationStalled ? "red" : "orange"}>
            <div>
              节点切换：{stageLabels[stage] || stage}
              {rule.migrationStalled ? "（已超时或多次检查失败，已停滞）" : ""}
              {rule.migrationMessage ? `；${rule.migrationMessage}` : ""}
              。原节点在切流前继续服务。
              <div className="actions mt8 wrap">
                {stage !== "tightening_acl" && (
                  <Button
                    className="small"
                    disabled={busy}
                    onClick={() =>
                      void run(
                        "cancel-migration",
                        "取消此规则的节点切换？新准备的节点段将撤销，此规则保持原节点。",
                      )
                    }
                  >
                    取消切换
                  </Button>
                )}
                {(stage === "preparing_downstream" ||
                  stage === "verifying_new_exit") && (
                  <Button
                    className="small danger"
                    disabled={busy}
                    onClick={() =>
                      void run(
                        "force-cutover",
                        "跳过新出口连通检查，新节点段全部就绪后立即切流？若新出口无法连通目标，业务会中断。",
                      )
                    }
                  >
                    跳过检查强制切流
                  </Button>
                )}
              </div>
            </div>
          </Notice>
        )}
        {rule.graceUntil > now && (
          <Notice tone="orange">
            <div>
              双入口过渡中：旧入口还会服务约 {hoursLeft(rule.graceUntil)}{" "}
              小时（至 {date(rule.graceUntil)}）。
              <div className="mt8">
                <Button
                  className="small"
                  disabled={busy}
                  onClick={() =>
                    void run(
                      "end-grace",
                      "立即结束双入口过渡？旧入口将撤销，仍使用旧配置的客户端会断开。",
                    )
                  }
                >
                  立即结束过渡
                </Button>
              </div>
            </div>
          </Notice>
        )}
        {(rule.retiringPending > 0 || stage === "tightening_acl") && (
          <Notice>
            <div>
              {rule.retiringPending > 0
                ? `业务已迁出，旧节点停止待确认（端口保留）：${rule.retiringPending} 段。`
                : "已切流，保留节点的来源白名单将在上游确认后收紧。"}
              节点长期离线时，可先用在线整站备份（菜单
              8）留存数据，再强制完成退场。
              <div className="mt8">
                <Button
                  className="small danger"
                  disabled={busy}
                  onClick={() =>
                    void run(
                      "force-retire",
                      "强制完成退场？旧节点段立即撤销、白名单立即收紧，不再等待离线节点确认；仍发往旧节点的流量会丢失。",
                    )
                  }
                >
                  强制完成退场
                </Button>
              </div>
            </div>
          </Notice>
        )}
        {cross && (
          <Notice tone="orange">
            <div>
              跨线路迁移（{cross.role === "source" ? "源规则" : "目标规则"}）：
              {cross.role === "source" ? "迁往" : "来自"}「
              {cross.otherRouteName || cross.otherRouteId || "—"}」。
              {cross.downloadReadyAt > 0
                ? `新配置已于 ${date(cross.downloadReadyAt)} 就绪`
                : "新规则准备中"}
              {cross.sourceGraceUntil > 0
                ? `，旧规则将于 ${date(cross.sourceGraceUntil)} 停用。`
                : "。"}
              {cross.downloadReadyAt > 0 &&
                !(cross.role === "source" && rule.state === "revoking") && (
                  <div className="mt8">
                    <Button
                      className="small"
                      disabled={busy}
                      onClick={() =>
                        void run(
                          "finalize-migration",
                          "立即停用旧线路上的规则？尚未切换的客户端会断开。",
                        )
                      }
                    >
                      立即停用旧规则
                    </Button>
                  </div>
                )}
            </div>
          </Notice>
        )}
        {rule.frontOpKind && (
          <Notice>
            前置机{frontKinds[rule.frontOpKind] || "部署"}中：
            {rule.frontOpStage === "deploying" ? "部署中" : "等待入口放行"}。
          </Notice>
        )}
        {rule.frontReprovisionNeeded && !rule.frontOpKind && (
          <Notice tone="orange">
            入口已更换，等待用户更新自备前置机；更新前经前置机的连接不可用。
          </Notice>
        )}
        {message && <Notice tone="green">{message}</Notice>}
        {error && <Notice tone="red">{error}</Notice>}
      </div>
    </section>
  );
}
