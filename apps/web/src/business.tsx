import { useEffect, useRef, useState } from "react";
import { api, post, array, requestID, download, RecordData } from "./api";
import {
  Header,
  Button,
  Field,
  Check,
  Notice,
  Table,
  Modal,
  ConfirmModal,
  Select,
  Badge,
  Empty,
  ErrorNotice,
  AsyncForm,
  useData,
  useVisibleInterval,
  leaves,
  date,
  gb,
} from "./ui";
import { clearPageFilter, peekPageFilter } from "./navigation";
import {
  ConfigUpload,
  SSHFields,
  SSH,
  prepareSSH,
  TaskDetail,
  withoutSecrets,
} from "./tools";
import { PaymentReturn, orderStateLabel } from "./payment-return";
import {
  PaymentConflicts,
  ResolveOrderDialog,
  orderMatches,
  orderStateFilters,
} from "./order-resolve";
import { relayMemberLabel, relayNeedsRecovery } from "./relay-status";
import { RelayStatusDetail } from "./relay-status-view";
import { LineInfoView } from "./line-info";
import { RuleVerify } from "./relay-verify";
import { MemberRuleChange, memberFrontAction } from "./rule-change";

export function Account({
  user,
  onRefresh,
}: {
  user: RecordData;
  onRefresh: () => void;
}) {
  const [message, setMessage] = useState("");
  return (
    <>
      <Header
        title="账户与邮箱验证"
        sub="验证当前注册邮箱，保障账号和免费工具的使用。"
      />
      <div className="card">
        <div className="between">
          <div>
            <h2>{user.email}</h2>
            <p className="muted mt8">
              {user.emailVerifiedAt
                ? "验证时间：" + date(user.emailVerifiedAt)
                : "当前邮箱尚未验证"}
            </p>
          </div>
          <Badge tone={user.emailVerifiedAt ? "green" : "orange"}>
            {user.emailVerifiedAt ? "已验证" : "未验证"}
          </Badge>
        </div>
        {!user.emailVerifiedAt && (
          <div className="mt24">
            <Button
              onClick={async () => {
                try {
                  await post("/api/auth/email/send", {
                    email: user.email,
                    purpose: "verify",
                  });
                  setMessage("验证码已发送，请检查收件箱。");
                } catch (e) {
                  setMessage((e as Error).message);
                }
              }}
            >
              获取验证码
            </Button>
            {message && (
              <div className="mt16">
                <Notice>{message}</Notice>
              </div>
            )}
            <AsyncForm
              label="确认验证"
              onSubmit={(f) =>
                post("/api/auth/email/verify", { code: f.get("code") })
              }
              onDone={onRefresh}
            >
              <div className="mt16">
                <Field
                  label="邮箱验证码"
                  name="code"
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  required
                />
              </div>
            </AsyncForm>
          </div>
        )}
      </div>
    </>
  );
}
export function Wallet({
  onRefresh,
  onNavigate,
}: {
  onRefresh: () => void;
  onNavigate?: (view: string) => void;
}) {
  const { data, error, reload } = useData("/api/wallet");
  const [code, setCode] = useState("");
  return (
    <>
      <Header title="我的枫叶" sub="兑换枫叶后，枫叶可用于兑换权益">
        {onNavigate && (
          <Button primary onClick={() => onNavigate("plans")}>
            去枫叶兑换权益 →
          </Button>
        )}
      </Header>
      <ErrorNotice error={error} />
      <div className="grid2">
        <div className="card">
          <div className="eyebrow">可用枫叶</div>
          <div className="stat-value">{leaves(data?.balanceCents)} 个</div>
          {onNavigate && (
            <div className="mt16">
              <Button onClick={() => onNavigate("plans")}>
                使用枫叶兑换权益
              </Button>
            </div>
          )}
        </div>
        <div className="card">
          <h3>枫叶兑换</h3>
          <AsyncForm
            label="确认兑换"
            onSubmit={() =>
              post("/api/wallet/redeem", {
                code: code.trim(),
                requestId: requestID(),
              })
            }
            onDone={() => {
              setCode("");
              reload();
              onRefresh();
            }}
          >
            <div className="mt16">
              <Field
                label="兑换码"
                name="code"
                value={code}
                onChange={(e) => setCode(e.target.value)}
                placeholder="请输入兑换码"
                required
              />
            </div>
          </AsyncForm>
        </div>
      </div>
      <div className="card flush mt24">
        <Table
          headers={["时间", "明细", "使用兑换码", "枫叶", "变动后枫叶"]}
          rows={array(data, "ledger").map((l) => [
            date(l.createdAt),
            (
              {
                余额购买套餐: "枫叶兑换权益",
                余额卡密兑换: "兑换码兑换",
              } as Record<string, string>
            )[l.reason] ||
              l.reason ||
              l.kind,
            l.cardCode ? <code>{l.cardCode}</code> : "—",
            `${l.amountCents >= 0 ? "+" : "-"} ${leaves(Math.abs(l.amountCents))} 个`,
            `${leaves(l.balanceAfter)} 个`,
          ])}
        />
      </div>
    </>
  );
}

type PlanEligibility = { eligible: boolean; reason: string };

// Accept both the per-plan shape and the keyed response shape so the UI keeps
// the policy explanation attached to the exact plan the server evaluated.
export function planEligibility(
  response: RecordData | null,
  plan: RecordData,
): PlanEligibility {
  const keyed =
    response?.eligibility?.[plan.id] ||
    response?.eligibilities?.[plan.id] ||
    {};
  const nested = plan.eligibility || {};
  const explicit = [plan.eligible, nested.eligible, keyed.eligible].find(
    (value) => typeof value === "boolean",
  );
  const reason = String(
    plan.reason || plan.ineligibleReason || nested.reason || keyed.reason || "",
  ).trim();
  return { eligible: explicit !== false, reason };
}

export function Plans({
  user,
  onRefresh,
  onNavigate,
}: {
  user: RecordData;
  onRefresh: () => void;
  onNavigate?: (view: string) => void;
}) {
  const { data, error } = useData("/api/plans"),
    {
      data: channels,
      reload: reloadChannels,
      setData: setChannels,
    } = useData("/api/payment-channels");
  const [selected, setSelected] = useState<RecordData | null>(null),
    [order, setOrder] = useState<RecordData | null>(null);
  return (
    <>
      <Header title="枫叶兑换" sub="按使用时间和流量选择适合自己的权益。">
        {onNavigate && (
          <Button onClick={() => onNavigate("wallet")}>
            去我的枫叶 / 兑换码充值 →
          </Button>
        )}
      </Header>
      <ErrorNotice error={error} />
      <div className="summary between">
        <span>
          可用枫叶：<strong>{leaves(user.balanceCents)} 个</strong>
        </span>
        {onNavigate && (
          <Button className="small" onClick={() => onNavigate("wallet")}>
            前往兑换码充值
          </Button>
        )}
      </div>
      <div className="grid3 plans mt24">
        {array(data, "plans").map((p) => {
          const policy = planEligibility(data, p);
          const purchaseLimitReached = !!(
            p.maxPurchasesPerUser &&
            (data?.purchasedCounts?.[p.id] || 0) >= p.maxPurchasesPerUser
          );
          const emailRequired = !!(
            data?.purchaseRequireVerifiedEmail && !user.emailVerifiedAt
          );
          const finite = Number(p.maxActiveHolders || 0) > 0;
          const full = finite && Number(p.remainingSeats ?? 1) <= 0;
          // The server clears soldOut only for a holder exempt from the
          // seat limit, and keeps eligible only when renewal still passes.
          const holderRenewal = full && !p.soldOut && policy.eligible;
          const blockedReason = !policy.eligible
            ? policy.reason || "当前账号暂不符合此权益的兑换条件"
            : purchaseLimitReached
              ? "已达到此权益的兑换次数上限"
              : emailRequired
                ? "请先验证邮箱再兑换权益"
                : "";
          return (
            <div className="card" key={p.id}>
              <div className="between">
                <h3>{p.name}</h3>
                <div className="actions">
                  <Badge tone="orange">L{p.level || 1}</Badge>
                  {!p.enabled && <Badge>已下架 · 仅限当前持有人续兑</Badge>}
                  {p.enabled && p.currentHoldersOnly && (
                    <Badge>仅限当前持有人续兑</Badge>
                  )}
                  {full && (
                    <Badge tone={holderRenewal ? "orange" : "red"}>
                      {holderRenewal ? "名额已满 · 当前持有人可续兑" : "名额已满"}
                    </Badge>
                  )}
                </div>
              </div>
              <div className="price num">
                {leaves(p.priceCents)} 个枫叶
                <span>/{p.days}天</span>
              </div>
              <p className="muted">{gb(p.trafficBytes)} GB 总流量额度</p>
              <p className="mt8">每条规则上下行各 {p.rateMbps} Mbps</p>
              <ul className="features">
                <li>可使用 L1 至 L{p.level || 1} 等级线路</li>
                <li>每条线路独立配置</li>
                <li>
                  {p.maxPurchasesPerUser
                    ? `每位用户限兑${p.maxPurchasesPerUser}次，已兑换${data?.purchasedCounts?.[p.id] || 0}次`
                    : "兑换次数不限"}
                </li>
                {finite && (
                  <li>
                    剩余名额 {Math.max(0, Number(p.remainingSeats || 0))} / 上限{" "}
                    {p.maxActiveHolders}
                  </li>
                )}
                {!p.enabled ? (
                  <li>已下架，仅当前仍有效且持有此权益的用户可续兑</li>
                ) : p.currentHoldersOnly ? (
                  <li>仅当前仍有效且持有此权益的用户可续兑</li>
                ) : null}
              </ul>
              {blockedReason && (
                <p className="muted plan-ineligible" role="status">
                  {blockedReason}
                </p>
              )}
              <Button
                primary
                className="block"
                disabled={!!blockedReason}
                onClick={() => {
                  setChannels(null);
                  reloadChannels();
                  setSelected(p);
                }}
              >
                {blockedReason ? "暂不可兑换" : "选择权益"}
              </Button>
            </div>
          );
        })}
      </div>
      {!array(data, "plans").length && <Empty>暂无可兑换权益</Empty>}
      {data?.purchaseRequireVerifiedEmail && !user.emailVerifiedAt && (
        <Notice tone="orange">
          兑换权益前需验证邮箱，请前往“账户与邮箱验证”。
        </Notice>
      )}
      <div className="mt24">
        <Notice>
          本站捐赠权益提供的中转服务不承诺 100%
          可用性。如您对稳定性要求较高，建议使用本站免费工具搭配自备服务器部署中转，或选择专业游戏加速器。
        </Notice>
        <div className="mt16">
          <Notice>
            再次兑换条件：剩余时间少于30天，或剩余流量少于10GB。新权益覆盖旧的剩余时间与流量，不叠加。
          </Notice>
        </div>
      </div>
      {selected && (
        <Modal
          title={"兑换 " + selected.name}
          onClose={() => setSelected(null)}
        >
          <AsyncForm
            label="确认兑换"
            onSubmit={async (f) => {
              const o = await post("/api/orders", {
                planId: selected.id,
                channelId: f.get("channelId"),
                requestId: requestID(),
                confirmReplace: true,
              });
              setOrder(o.order || o);
              setSelected(null);
              onRefresh();
            }}
          >
            <p className="price">{leaves(selected.priceCents)} 个枫叶</p>
            <Select label="兑换方式" name="channelId">
              <option value="balance">枫叶</option>
              {array(channels, "channels").map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name}
                </option>
              ))}
            </Select>
            <Check required label="我理解新权益将覆盖旧的剩余时间和流量" />
          </AsyncForm>
        </Modal>
      )}
      {order && (
        <Modal title="兑换已创建" onClose={() => setOrder(null)}>
          {order.channelId !== "balance" && order.amountCents > 0 ? (
            <PaymentReturn
              key={order.id}
              orderID={order.id}
              onPaid={onRefresh}
              onOrder={setOrder}
            />
          ) : (
            <Notice tone="orange">
              兑换状态：
              {order.state === "paid"
                ? "兑换成功，权益已生效"
                : order.state === "fulfilled"
                  ? "兑换成功，权益已生效"
                  : "待兑换"}
            </Notice>
          )}
          {order.paymentUrl && order.state === "pending" && (
            <a
              className="btn primary mt16"
              href={order.paymentUrl}
              rel="noreferrer"
              target="_blank"
            >
              前往支付
            </a>
          )}
          <p className="muted mt16">
            兑换结果以服务端通知为准，可在兑换记录查看。
          </p>
        </Modal>
      )}
    </>
  );
}
// Short labels for the order table; the return page uses the longer ones.
export function orderListLabel(o: RecordData, admin = false): string {
  if (o.state === "refunded")
    return o.resolution === "credited_wallet" ? "已转入枫叶" : "已线下退款";
  return (
    (
      {
        paid: "兑换成功",
        fulfilled: "权益已生效",
        pending: "待兑换",
        paid_review: "待人工核对",
        refund_pending: admin ? "线下退款处理中" : "退款处理中",
        expired: "已过期",
        cancelled: "已取消",
      } as Record<string, string>
    )[o.state] || orderStateLabel(o)
  );
}

export function Orders({
  admin = false,
  returnOrderID = null,
  onPaid,
  onDismissReturn,
}: {
  admin?: boolean;
  returnOrderID?: string | null;
  onPaid?: () => void;
  onDismissReturn?: () => void;
}) {
  const { data, error, reload } = useData(
    admin ? "/api/admin/orders" : "/api/orders",
  );
  const [message, setMessage] = useState(""),
    [stateFilter, setStateFilter] = useState("all"),
    [query, setQuery] = useState(() =>
      admin ? peekPageFilter("orders")?.q || "" : "",
    ),
    [resolving, setResolving] = useState<RecordData | null>(null);
  useEffect(() => {
    if (admin && peekPageFilter("orders")) clearPageFilter("orders");
  }, [admin]);
  const orders = array(data, "orders").filter(
    (o) => !admin || orderMatches(o, stateFilter, query),
  );
  async function cancel(o: RecordData) {
    if (
      !confirm(
        o.seatWaitlisted
          ? "取消这笔等待空位的兑换？取消后可重新选择权益。"
          : "取消这笔待兑换记录？若已在支付页面付款，请勿取消，等待结果即可。",
      )
    )
      return;
    try {
      await post(`/api/orders/${encodeURIComponent(o.id)}/cancel`, {});
      setMessage("");
    } catch (e) {
      setMessage((e as Error).message);
    }
    reload();
  }
  return (
    <>
      <Header
        title={admin ? "兑换记录管理" : "兑换记录"}
        sub="兑换结果由服务端验签后确认。"
      >
        <Button onClick={reload}>刷新</Button>
      </Header>
      <ErrorNotice error={error || message} />
      {returnOrderID && (
        <PaymentReturn
          key={returnOrderID}
          orderID={returnOrderID}
          onPaid={() => {
            reload();
            onPaid?.();
          }}
          onDismiss={onDismissReturn}
        />
      )}
      {admin && (
        <div className="form-grid" role="search" aria-label="筛选兑换记录">
          <Select
            label="兑换状态"
            value={stateFilter}
            onChange={(e) => setStateFilter(e.target.value)}
          >
            {orderStateFilters.map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </Select>
          <Field
            label="兑换编号 / 邮箱 / 交易号"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </div>
      )}
      <div className="card flush">
        <Table
          headers={[
            "兑换编号",
            ...(admin ? ["用户邮箱"] : []),
            "权益",
            "枫叶",
            "兑换状态",
            "时间",
            "操作",
          ]}
          rows={orders.map((o) => [
            <span className="mono">{o.id}</span>,
            ...(admin ? [o.userEmail || o.userId] : []),
            o.plan?.name,
            `${leaves(o.amountCents)} 个`,
            <>
              <Badge
                tone={
                  ["paid_review", "refund_pending"].includes(o.state)
                    ? "red"
                    : "orange"
                }
              >
                {orderListLabel(o, admin)}
              </Badge>
              {o.state === "pending" && o.seatWaitlisted && (
                <Badge tone="red">等待空位</Badge>
              )}
              {o.reviewReason && <small>{o.reviewReason}</small>}
              {o.state === "pending" && o.seatWaitlisted && (
                <small>
                  名额调整，正在等待空位；原截止时间 {date(o.expiresAt)}。
                </small>
              )}
              {o.state === "pending" && !o.seatWaitlisted && (
                <small>
                  原订单处理中，将于 {date(o.expiresAt)}{" "}
                  到期；处理完成或到期后可再次兑换。
                </small>
              )}
            </>,
            date(o.createdAt),
            admin ? (
              ["paid_review", "refund_pending"].includes(o.state) ? (
                <Button onClick={() => setResolving(o)}>
                  {o.state === "paid_review" ? "处置" : "登记退款 / 退回"}
                </Button>
              ) : (
                "—"
              )
            ) : (
              <div className="actions">
                {o.paymentUrl && o.state === "pending" && (
                  <a
                    className="btn"
                    target="_blank"
                    rel="noreferrer"
                    href={o.paymentUrl}
                  >
                    继续兑换
                  </a>
                )}
                {o.state === "pending" && o.expiresAt > Date.now() ? (
                  <Button onClick={() => void cancel(o)}>取消兑换</Button>
                ) : (
                  "—"
                )}
              </div>
            ),
          ])}
        />
      </div>
      {admin && resolving && (
        <ResolveOrderDialog
          key={resolving.id}
          order={resolving}
          onClose={() => setResolving(null)}
          onDone={() => {
            setResolving(null);
            reload();
          }}
        />
      )}
      {admin && <PaymentConflicts />}
    </>
  );
}
// With enforcement, a new rule is handed out only after its target passed.
function verifyHoldsDownload(rule: RecordData) {
  const verify = rule.verify;
  return (
    rule.verifyMode === "enforce" &&
    !!verify &&
    !verify.passedAt &&
    ["pending", "failed"].includes(verify.state)
  );
}

function configTargetSummary(config: RecordData | null): string {
  const server = config?.profiles?.[0]?.servers?.[0];
  const host = String(server?.ipAddress || server?.domainName || "").trim();
  const port = server?.portBindings?.[0]?.port;
  return host && port ? `${host}:${port}` : host;
}

function ruleStepStates(rule: RecordData, routeOnline: boolean) {
  const step1: "done" = "done";
  const failed =
    rule.state === "failed" ||
    rule.state === "paused" ||
    rule.syncState === "config_error" ||
    rule.state === "revoking";
  const confirmed =
    !failed &&
    rule.state === "active" &&
    (!rule.syncState || rule.syncState === "active");
  const step2: "done" | "active" | "error" = failed
    ? "error"
    : confirmed
      ? "done"
      : "active";
  const ready = confirmed && routeOnline && !verifyHoldsDownload(rule);
  const step3: "done" | "active" | "" = ready
    ? "done"
    : confirmed && verifyHoldsDownload(rule)
      ? "active"
      : "";
  return [
    { label: "1. 已提交", state: step1 },
    { label: "2. 节点确认", state: step2 },
    { label: "3. 全链路就绪", state: step3 },
  ];
}

export function Routes({
  user,
  onNavigate,
  onRefresh,
}: {
  user: RecordData;
  onNavigate?: (view: string) => void;
  onRefresh?: () => void;
}) {
  const [frontTask, setFrontTask] = useState<RecordData | null>(null);
  const { data, error, reload } = useData("/api/routes"),
    { data: rulesData, reload: reloadRules } = useData("/api/user/rules");
  const [selected, setSelected] = useState<RecordData | null>(null),
    [config, setConfig] = useState<RecordData | null>(null),
    [lastUploaded, setLastUploaded] = useState<{
      config: RecordData;
      target: string;
    } | null>(null),
    [deleting, setDeleting] = useState<{
      route: RecordData;
      rule: RecordData;
    } | null>(null),
    [confirmReset, setConfirmReset] = useState(false),
    [front, setFront] = useState<SSH>({
      host: "",
      port: 22,
      user: "root",
      password: "",
      fingerprint: "",
    }),
    [useFront, setUseFront] = useState(false),
    [frontOp, setFrontOp] = useState<{
      route: RecordData;
      kind: "attach" | "reprovision";
    } | null>(null),
    [message, setMessage] = useState(""),
    [diagnosis, setDiagnosis] = useState<RecordData | null>(null),
    [diagnosing, setDiagnosing] = useState(false),
    [diagnosisError, setDiagnosisError] = useState("");
  // Each diagnosis request takes a number; closing the dialog or starting
  // another one makes an older answer stale, so a late reply never reopens
  // a closed dialog or replaces a newer result.
  const diagnosisSeq = useRef(0);
  async function diagnose(route: RecordData, exit?: number) {
    const seq = ++diagnosisSeq.current;
    setDiagnosing(true);
    setDiagnosisError("");
    if (exit === undefined) setMessage("");
    try {
      const result = await post(
        `/api/user/routes/${route.id}/diagnose` +
          (exit === undefined ? "" : `?exit=${exit}`),
        {},
      );
      if (seq === diagnosisSeq.current) setDiagnosis({ route, result });
    } catch (e) {
      if (seq !== diagnosisSeq.current) return;
      // Inside the dialog the page message is hidden behind it.
      if (exit === undefined) setMessage((e as Error).message);
      else setDiagnosisError((e as Error).message);
    } finally {
      if (seq === diagnosisSeq.current) setDiagnosing(false);
    }
  }
  function closeDiagnosis() {
    diagnosisSeq.current++;
    setDiagnosing(false);
    setDiagnosisError("");
    setDiagnosis(null);
  }
  const rules = array(rulesData, "rules");
  const userRate =
    rulesData?.userRateMbps ?? data?.userRateMbps ?? user.rateMbps;
  const trafficTotal = Number(
    rulesData?.userTrafficTotal ?? user.trafficTotal ?? 0,
  );
  const trafficUsed = Number(
    rulesData?.userTrafficUsed ?? user.trafficUsed ?? 0,
  );
  const trafficRemaining = Math.max(0, trafficTotal - trafficUsed);
  const trafficPercent =
    trafficTotal > 0
      ? Math.min(100, Math.round((trafficUsed / trafficTotal) * 100))
      : 0;
  const existingTarget = (() => {
    const first = rules.find((r) => r.targetHost);
    if (!first) return "";
    return first.targetPort
      ? `${first.targetHost}:${first.targetPort}`
      : String(first.targetHost);
  })();
  async function action(fn: () => Promise<unknown>) {
    try {
      await fn();
      reload();
      reloadRules();
      onRefresh?.();
      setMessage("");
    } catch (e) {
      setMessage((e as Error).message);
    }
  }
  useVisibleInterval(() => {
    reloadRules();
    reload();
  }, 5000);
  function openFront(route: RecordData, kind: "attach" | "reprovision") {
    setFront({
      host: "",
      port: 22,
      user: "root",
      password: "",
      fingerprint: "",
    });
    setFrontOp({ route, kind });
  }
  return (
    <>
      <Header
        title="选择线路，独立配置"
        sub="每条线路单独上传MSBOOST配置并创建MSBOOST中转配置。"
      />
      <ErrorNotice error={error || message} />
      <div className="grid4">
        <div className="card stat">
          <div className="stat-top">剩余时间</div>
          <div className="stat-value">
            {Math.max(0, Math.ceil((user.expiresAt - Date.now()) / 86400000)) +
              " 天"}
          </div>
        </div>
        <div className="card stat">
          <div className="stat-top">剩余流量</div>
          <div className="stat-value">{gb(trafficRemaining)} GB</div>
          {trafficTotal > 0 && (
            <div style={{ marginTop: 8 }}>
              <div
                className="progress"
                role="progressbar"
                aria-label="流量已用比例"
                aria-valuenow={trafficPercent}
                aria-valuemin={0}
                aria-valuemax={100}
              >
                <span style={{ width: `${trafficPercent}%` }} />
              </div>
              <small>
                已用 {gb(trafficUsed)} / {gb(trafficTotal)} GB（{trafficPercent}%）
              </small>
            </div>
          )}
        </div>
        <div className="card stat">
          <div className="stat-top">当前每规则限速</div>
          <div className="stat-value">{userRate} Mbps</div>
        </div>
        <div className="card stat">
          <div className="stat-top">已配置线路</div>
          <div className="stat-value">{rules.length} 条</div>
        </div>
      </div>
      <p className="muted mt16">
        每条中转规则独立限速，上下行分别计算；实际取用户限速与线路上限的较小值。
      </p>
      <div className="summary mt24 between">
        <span>
          同一账号所有线路必须中转同一个 MSBOOST 节点配置
          {existingTarget ? `（当前目标：${existingTarget}）` : ""}。
        </span>
        <Button
          disabled={rules.some(
            (rule) => relayNeedsRecovery(rule) || rule.stopStatus === "pending",
          )}
          onClick={() => {
            if (
              rules.some(
                (rule) =>
                  relayNeedsRecovery(rule) || rule.stopStatus === "pending",
              )
            )
              return;
            setConfirmReset(true);
          }}
        >
          更换统一目标
        </Button>
      </div>
      <div className="grid3 mt24">
        {array(data, "routes").map((route) => {
          const rule = rules.find((r) => r.routeId === route.id);
          return (
            <div className="card route-card" key={route.id}>
              <div className="between">
                <h3>{route.name}</h3>
                <div className="actions">
                  <Badge>L{Math.max(1, Number(route.level) || 1)}</Badge>
                  <Badge tone={route.online ? "green" : "orange"}>
                    {route.online ? "线路在线" : "线路离线"}
                  </Badge>
                </div>
              </div>
              <LineInfoView info={route.lineInfo} />
              <div className="route-facts">
                <div>
                  <small>此线路每规则有效限速</small>
                  <b>{rule?.effectiveRateMbps ?? route.rateMbps} Mbps</b>
                </div>
                <div>
                  <small>自备前置机</small>
                  <b>{route.requireFront ? "必须" : "可选"}</b>
                </div>
                <div>
                  <small>配置状态</small>
                  <b>
                    {rule ? relayMemberLabel(rule, route.online) : "尚未配置"}
                  </b>
                </div>
                {rule?.udp && (
                  <div>
                    <small>UDP</small>
                    <b>{rule.udp === "on" ? "已开启" : rule.verify?.state === "exempt" ? "仅 TCP，需联系管理员取消豁免并通过校验后开启 UDP" : "校验通过后开启"}</b>
                  </div>
                )}
              </div>
              {rule && (
                <div className="step-strip" aria-label="线路生效进度">
                  {ruleStepStates(rule, !!route.online).map((step) => (
                    <span
                      key={step.label}
                      className={`step-pill ${step.state}`}
                    >
                      {step.label}
                    </span>
                  ))}
                </div>
              )}
              {rule && (
                <RelayStatusDetail
                  rule={rule}
                  routeOnline={route.online}
                  member
                />
              )}
              {rule && (
                <RuleVerify
                  rule={rule}
                  routeId={route.id}
                  onDone={reloadRules}
                />
              )}
              {rule && (
                <MemberRuleChange
                  rule={rule}
                  routeId={route.id}
                  onAction={action}
                  onFront={(kind) => openFront(route, kind)}
                />
              )}
              {rule?.frontStatus === "check_customer_vps" && (
                <Notice tone="orange">
                  前置机执行结果需要核查。请核查并按本次任务清理残留；完成前会保留线路端口，不要重复部署。
                </Notice>
              )}
              {rule?.frontTaskId && (
                <Button
                  onClick={() =>
                    void action(async () => {
                      const result = await api(
                        `/api/tasks/${rule.frontTaskId}`,
                      );
                      setFrontTask(result.task || result);
                    })
                  }
                >
                  前置机任务 / 定向清理
                </Button>
              )}
              <div className="route-action">
                {rule ? (
                  <div className="actions">
                    <Button
                      primary
                      disabled={verifyHoldsDownload(rule)}
                      onClick={() =>
                        void action(async () =>
                          download(
                            await api(`/api/user/routes/${route.id}/config`),
                            route.name + ".json",
                          ),
                        )
                      }
                    >
                      {verifyHoldsDownload(rule)
                        ? "校验通过后可下载"
                        : "中转配置下载"}
                    </Button>
                    <Button
                      disabled={diagnosing || relayNeedsRecovery(rule)}
                      onClick={() => {
                        if (diagnosing || relayNeedsRecovery(rule)) return;
                        void diagnose(route);
                      }}
                    >
                      {diagnosing ? "诊断中…" : "诊断"}
                    </Button>
                    <Button
                      disabled={
                        relayNeedsRecovery(rule) ||
                        ["revoking", "awaiting_front"].includes(rule.state) ||
                        (rule.state === "paused" &&
                          rule.verify?.state === "paused")
                      }
                      onClick={() =>
                        !relayNeedsRecovery(rule) &&
                        void action(() =>
                          post(
                            `/api/user/routes/${route.id}/rules`,
                            { paused: rule.state !== "paused" },
                            "PATCH",
                          ),
                        )
                      }
                    >
                      {rule.state === "paused" ? "恢复" : "暂停"}
                    </Button>
                    {memberFrontAction(rule) && !rule.frontReprovisionNeeded && (
                      <Button
                        onClick={() =>
                          openFront(
                            route,
                            memberFrontAction(rule) as "attach" | "reprovision",
                          )
                        }
                      >
                        {memberFrontAction(rule) === "attach"
                          ? "绑定自备前置机"
                          : "更新自备前置机"}
                      </Button>
                    )}
                    <Button
                      disabled={relayNeedsRecovery(rule)}
                      onClick={() => {
                        if (relayNeedsRecovery(rule)) return;
                        setDeleting({ route, rule });
                      }}
                    >
                      删除
                    </Button>
                  </div>
                ) : (
                  <Button
                    primary
                    disabled={!!route.admissionsClosed || !route.online}
                    onClick={() => {
                      setSelected(route);
                      setUseFront(!!route.requireFront);
                      setConfig(null);
                      setFront({
                        host: "",
                        port: 22,
                        user: "root",
                        password: "",
                        fingerprint: "",
                      });
                    }}
                  >
                    {route.admissionsClosed ? "暂停接纳新配置" : "配置中转"}
                  </Button>
                )}
              </div>
              {rule?.udp === "on" && (
                <div className="mt8">
                  <Notice tone="green">
                    <div>
                      <strong>UDP 已就绪，请重新下载配置</strong>
                      <div>
                        这条中转同时支持 TCP 和 UDP，在启动器里选 UDP 需要 v1.2.0 或更新版本的 MSBOOST 启动器。之前下载的配置只有 TCP，要用 UDP 请重新下载。
                      </div>
                      {!verifyHoldsDownload(rule) && (
                        <div className="mt8">
                          <Button
                            className="small"
                            onClick={() =>
                              void action(async () =>
                                download(
                                  await api(
                                    `/api/user/routes/${route.id}/config`,
                                  ),
                                  route.name + ".json",
                                ),
                              )
                            }
                          >
                            下载新版配置（含 UDP）
                          </Button>
                        </div>
                      )}
                    </div>
                  </Notice>
                </div>
              )}
            </div>
          );
        })}
      </div>
      {!array(data, "routes").length && (
        <Empty>暂无可用线路，请联系管理员。</Empty>
      )}
      {selected && (
        <Modal
          title={"配置中转 · " + selected.name}
          onClose={() => {
            setSelected(null);
            setConfig(null);
            // Password, private key and passphrase all leave with the dialog.
            setFront(withoutSecrets(front));
          }}
        >
          <AsyncForm
            label="确认配置此线路"
            onSubmit={async () => {
              if (!config) throw new Error("请上传此线路的节点配置");
              const preparedFront = useFront
                ? await prepareSSH(front, setFront)
                : undefined;
              await post(`/api/user/routes/${selected.id}/rules`, {
                config,
                requestId: requestID(),
                ...(preparedFront ? { front: preparedFront } : {}),
              });
              const target = configTargetSummary(config);
              setLastUploaded({ config, target });
              setSelected(null);
              setConfig(null);
              setFront(withoutSecrets(front));
              reloadRules();
              onRefresh?.();
            }}
          >
            {rules.length > 0 && (
              <Notice>
                <div>
                  当前账号已配置 {rules.length} 条线路
                  {existingTarget ? `（统一目标：${existingTarget}）` : ""}
                  ，新增线路必须使用同一份节点配置。
                  {lastUploaded && (
                    <div className="mt8 actions">
                      <Button
                        className="small"
                        onClick={() => setConfig(lastUploaded.config)}
                      >
                        一键复用已上传的节点配置
                        {lastUploaded.target ? `（${lastUploaded.target}）` : ""}
                      </Button>
                      {config === lastUploaded.config && (
                        <Badge tone="green">已填入上次上传配置</Badge>
                      )}
                    </div>
                  )}
                </div>
              </Notice>
            )}
            <ConfigUpload onLoad={setConfig} loaded={!!config} />
            <Check
              checked={useFront}
              disabled={selected.requireFront}
              onChange={(e) => setUseFront(e.target.checked)}
              label={
                selected.requireFront
                  ? "此线路要求自备前置机"
                  : "使用自备前置机"
              }
            />
            {useFront && (
              <SSHFields
                value={front}
                onChange={setFront}
                title="前置机 IP 地址"
              />
            )}
            <Notice tone="orange">
              仅创建当前线路。有效期间可以再次下载配置。到期后本站申请停止中转，离线节点需等待重新连接后执行；自备前置机由你自行清理。
            </Notice>
          </AsyncForm>
        </Modal>
      )}
      {frontOp && (
        <Modal
          title={`${frontOp.kind === "attach" ? "绑定" : "更新"}自备前置机 · ${frontOp.route.name}`}
          onClose={() => {
            setFrontOp(null);
            setFront(withoutSecrets(front));
          }}
        >
          <AsyncForm
            label="开始部署前置机"
            onSubmit={async () => {
              const prepared = await prepareSSH(front, setFront);
              await post(
                `/api/user/routes/${frontOp.route.id}/${frontOp.kind}-front`,
                { front: prepared },
              );
              setFrontOp(null);
              setFront(withoutSecrets(front));
              reloadRules();
            }}
          >
            <Notice>
              {frontOp.kind === "attach"
                ? "在你的 VPS 上部署前置中转，连接本线路入口。部署期间线路保持原设置运行，完成后客户端需改为经前置机连接。"
                : "在前置机上重新部署指向本线路当前入口的中转，用于入口更换后恢复连接，或改用另一台 VPS。部署期间线路保持原设置运行；改用新 VPS 时旧前置机由你自行清理。"}
            </Notice>
            <SSHFields
              value={front}
              onChange={setFront}
              title="前置机 IP 地址"
            />
            <Notice tone="orange">
              部署完成后请重新下载此线路的配置：入口将改为放行前置机，旧配置可能无法再连接。部署失败时线路保持原设置，可检查后重试。
            </Notice>
          </AsyncForm>
        </Modal>
      )}
      {deleting && (
        <Modal
          title={`删除线路 · ${deleting.route.name}`}
          onClose={() => setDeleting(null)}
        >
          {(deleting.rule.frontHost ||
            deleting.rule.frontTaskId ||
            deleting.route.requireFront) && (
            <Notice tone="orange">
              <div>
                <strong>建议先清理自备前置机残留</strong>
                <div>
                  这条线路使用了自备前置机
                  {deleting.rule.frontHost ? `（${deleting.rule.frontHost}）` : ""}
                  。直接删除本站规则不会自动清理前置机上的服务，建议先执行前置机定向清理再删除本线路。
                </div>
                <div className="mt8 actions">
                  {deleting.rule.frontTaskId ? (
                    <Button
                      primary
                      className="small"
                      onClick={() => {
                        const taskId = deleting.rule.frontTaskId;
                        setDeleting(null);
                        void action(async () => {
                          const result = await api(`/api/tasks/${taskId}`);
                          setFrontTask(result.task || result);
                        });
                      }}
                    >
                      打开前置机任务 / 定向清理
                    </Button>
                  ) : (
                    onNavigate && (
                      <Button
                        primary
                        className="small"
                        onClick={() => {
                          setDeleting(null);
                          onNavigate("relay");
                        }}
                      >
                        前往清理中转服务器配置
                      </Button>
                    )
                  )}
                </div>
              </div>
            </Notice>
          )}
          <p className="mt16">
            请求删除这条中转及服务器保存的配置？待节点停止确认前，端口及旧目标继续占用。
          </p>
          <div className="form-actions">
            <Button onClick={() => setDeleting(null)}>取消</Button>
            <Button
              className="danger"
              onClick={() => {
                const routeId = deleting.route.id;
                setDeleting(null);
                void action(() =>
                  api(`/api/user/routes/${routeId}/rules`, {
                    method: "DELETE",
                  }),
                );
              }}
            >
              确认删除中转
            </Button>
          </div>
        </Modal>
      )}
      {confirmReset && (
        <ConfirmModal
          title="更换统一目标"
          message="更换统一目标将撤销全部旧线路。待节点停止确认后，请逐条重新上传新目标配置。"
          confirmLabel="确认更换统一目标"
          danger
          onClose={() => setConfirmReset(false)}
          onConfirm={async () => {
            setConfirmReset(false);
            setLastUploaded(null);
            await action(() =>
              post("/api/user/target/reset", { confirm: true }),
            );
          }}
        />
      )}
      {frontTask && (
        <TaskDetail
          task={frontTask}
          owner={user.id}
          onClose={() => {
            setFrontTask(null);
            reloadRules();
          }}
        />
      )}
      {diagnosis && (
        <Modal title="中转诊断结果" onClose={closeDiagnosis}>
          {diagnosis.result.exitCount > 1 && (
            <div className="actions">
              {Array.from(
                { length: Math.min(8, diagnosis.result.exitCount) },
                (_, index) => (
                  <Button
                    key={index}
                    disabled={diagnosing}
                    onClick={() => void diagnose(diagnosis.route, index)}
                  >
                    检测出口 {index + 1}
                  </Button>
                ),
              )}
            </div>
          )}
          <ErrorNotice error={diagnosisError} />
          {diagnosis.result.checkedAt && (
            <p className="muted">
              检查时间：{new Date(diagnosis.result.checkedAt).toLocaleString()}
            </p>
          )}
          <div className="diagnosis-path">
            {String(
              diagnosis.result.path ||
                `出口节点(${diagnosis.result.routeName || diagnosis.route.name})->客户 MSBOOST`,
            ).replace(/\s*->\s*/g, "->")}
          </div>
          <div className="mini-grid mt24">
            <div className="card stat">
              <div className="stat-top">网络初检</div>
              <div className="stat-value">
                {diagnosis.result.status === "success" ||
                diagnosis.result.status === "ok" ||
                diagnosis.result.success === true
                  ? "初检通过"
                  : "初检失败"}
              </div>
            </div>
            <div className="card stat">
              <div className="stat-top">
                出口节点→客户 MSBOOST TCP 连接延迟(ms)
              </div>
              <div className="stat-value">
                {diagnosis.result.latencyMs ?? "—"}
              </div>
            </div>
          </div>
          {diagnosis.result.message && (
            <div className="mt16">
              <Notice tone="orange">{diagnosis.result.message}</Notice>
            </div>
          )}
          <p className="muted mt16">
            此结果只反映本次网络抽样；请在客户端实际测试游戏连接。
          </p>
          {diagnosis.result.error && (
            <div className="mt16">
              <Notice tone="red">{diagnosis.result.error}</Notice>
            </div>
          )}
          <div className="form-actions">
            <Button onClick={() => setDiagnosis(null)}>关闭</Button>
            <Button
              primary
              onClick={async () => {
                setDiagnosing(true);
                setMessage("");
                try {
                  const result = await post(
                    `/api/user/routes/${diagnosis.route.id}/diagnose?exit=${diagnosis.result.exitIndex || 0}`,
                    {},
                  );
                  setDiagnosis({ ...diagnosis, result });
                } catch (e) {
                  setMessage((e as Error).message);
                } finally {
                  setDiagnosing(false);
                }
              }}
              disabled={diagnosing}
            >
              {diagnosing ? "诊断中…" : "重新诊断"}
            </Button>
          </div>
        </Modal>
      )}
    </>
  );
}
export function Traffic({ status = false }: { status?: boolean }) {
  const { data, error, reload } = useData(
    status ? "/api/routes" : "/api/user/traffic",
  );
  return (
    <>
      <Header
        title={status ? "线路状态" : "流量统计"}
        sub={
          status
            ? "显示最近一次线路状态，实际连接请以客户端测试为准。"
            : "所有线路共享同一流量额度。"
        }
      >
        <Button onClick={reload}>刷新</Button>
      </Header>
      <ErrorNotice error={error} />
      {status ? (
        <div className="grid3">
          {array(data, "routes").map((r) => (
            <div className="card" key={r.id}>
              <h3>{r.name}</h3>
              <div className="mt16">
                <Badge tone={r.online ? "green" : "red"}>
                  {r.online ? "在线" : "离线 / 无新上报"}
                </Badge>
              </div>
            </div>
          ))}
        </div>
      ) : (
        <div className="card">
          <div className="mini-grid">
            {[
              ["权益总量", data?.trafficTotal],
              ["已用流量", data?.trafficUsed],
              [
                "剩余流量",
                Math.max(
                  0,
                  (data?.trafficTotal || 0) - (data?.trafficUsed || 0),
                ),
              ],
              [
                "本月累计",
                data?.months?.[new Date().toISOString().slice(0, 7)],
              ],
            ].map(([k, v]) => (
              <div key={k}>
                <small>{k}</small>
                <div className="stat-value">
                  {gb(Number(v) || 0)}
                  <span>GB</span>
                </div>
              </div>
            ))}
          </div>
          <div className="mt24">
            <Table
              headers={["月份", "累计流量"]}
              rows={Object.entries(data?.months || {})
                .sort(([a], [b]) => b.localeCompare(a))
                .map(([month, bytes]) => [month, gb(Number(bytes)) + " GB"])}
            />
          </div>
        </div>
      )}
    </>
  );
}
