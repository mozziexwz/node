import { useState } from "react";
import { post, array, type RecordData } from "./api";
import {
  Badge,
  Button,
  Check,
  ErrorNotice,
  Field,
  Modal,
  Notice,
  Table,
  date,
  useData,
} from "./ui";
import "./order-resolve.css";

// Admin order filters: state plus a case-insensitive match on the order id,
// member email or gateway trade number.
export function orderMatches(
  o: RecordData,
  state: string,
  query: string,
): boolean {
  if (state !== "all" && o.state !== state) return false;
  const text = query.trim().toLowerCase();
  if (!text) return true;
  return [o.id, o.userEmail, o.tradeNo].some((value) =>
    String(value || "")
      .toLowerCase()
      .includes(text),
  );
}

export const orderStateFilters: [string, string][] = [
  ["all", "全部状态"],
  ["paid_review", "待人工核对"],
  ["refund_pending", "线下退款处理中"],
  ["pending", "待兑换"],
  ["paid", "兑换成功"],
  ["refunded", "已退款"],
  ["cancelled", "已取消"],
  ["expired", "已过期"],
];

// Gateway amounts can carry fractions (an amount mismatch is recorded as
// received), so conflicts show exact yuan instead of whole leaves.
export function exactYuan(cents: number): string {
  const value = Math.trunc(Number(cents) || 0);
  return `${Math.trunc(value / 100)}.${String(Math.abs(value % 100)).padStart(2, "0")} 元`;
}

export function seatJudgement(check: RecordData | null | undefined): string {
  if (!check) return "";
  const limit = Number(check.maxActiveHolders || 0);
  const usage = `在持 ${check.activeHolders || 0} / 预占 ${check.reservedSeats || 0} / 上限 ${limit > 0 ? limit : "不限"}`;
  if (!check.fulfillable) return `${usage}；不能补发：${check.reason}`;
  return check.seatShortage
    ? `${usage}；名额不足，仅可在确认后超额补发`
    : `${usage}；当前可补发`;
}

export function ResolveOrderDialog({
  order,
  onClose,
  onDone,
}: {
  order: RecordData;
  onClose: () => void;
  onDone: () => void;
}) {
  const [note, setNote] = useState(""),
    [reference, setReference] = useState(""),
    [force, setForce] = useState(false),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false);
  const check = order.resolveCheck as RecordData | undefined;
  const review = order.state === "paid_review";
  async function submit(action: string, extra: RecordData = {}) {
    if (busy) return;
    if (
      action === "fulfill" &&
      force &&
      !confirm(
        `超额补发会让权益「${order.plan?.name}」超过上限（${seatJudgement(check)}），原获配的待付订单可能转为等待空位。确认继续？`,
      )
    )
      return;
    if (
      action === "start_offline_refund" &&
      !confirm("锁定后其他管理员不能再补发或转入枫叶。确认先锁定，再去支付网关退款？")
    )
      return;
    setBusy(true);
    setError("");
    try {
      await post(
        `/api/admin/orders/${encodeURIComponent(order.id)}/resolve`,
        { action, note, ...extra },
      );
      onDone();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <Modal title={`处置异常付款 · ${order.id}`} onClose={onClose}>
      <dl className="resolve-facts">
        <dt>用户</dt>
        <dd>{order.userEmail || order.userId}</dd>
        <dt>原权益</dt>
        <dd>{order.plan?.name || "—"}</dd>
        <dt>当前权益</dt>
        <dd>{check?.currentPlanName || "无有效权益"}</dd>
        <dt>交易号</dt>
        <dd className="mono">{order.tradeNo || "—"}</dd>
        <dt>收款时间</dt>
        <dd>{date(order.paidAt)}</dd>
        <dt>核对原因</dt>
        <dd>{order.reviewReason || "—"}</dd>
      </dl>
      {review && check && (
        <Notice tone={check.fulfillable && !check.seatShortage ? "" : "orange"}>
          实时席位判定：{seatJudgement(check)}
        </Notice>
      )}
      {review && (
        <Notice tone="orange">
          去支付网关退款之前，必须先“锁定并开始线下退款”；锁定后补发与转入枫叶均不可用。
        </Notice>
      )}
      {!review && (
        <Notice tone="red">
          线下退款处理中：锁定人 {order.refundLockedBy || "—"}，锁定时间{" "}
          {date(order.refundLockedAt)}。退款结果不明时请保持锁定，不要结案或退回。
        </Notice>
      )}
      <div className="mt16">
        <Field
          label="处置备注（2–200 字）"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          maxLength={200}
        />
      </div>
      {review && check?.fulfillable && check.seatShortage && (
        <Check
          checked={force}
          onChange={(e) => setForce(e.target.checked)}
          label="超额补发（只放行席位这一项，会写入审计）"
        />
      )}
      {!review && (
        <Field
          label="退款凭证 / 外部退款单号（4–128 字）"
          value={reference}
          onChange={(e) => setReference(e.target.value)}
          maxLength={128}
        />
      )}
      <div className="actions mt16">
        {review ? (
          <>
            <Button
              primary
              disabled={
                busy || !check?.fulfillable || (check.seatShortage && !force)
              }
              onClick={() =>
                void submit(
                  "fulfill",
                  check?.seatShortage ? { forceExceedSeats: true } : {},
                )
              }
            >
              补发权益
            </Button>
            <Button disabled={busy} onClick={() => void submit("credit_wallet")}>
              转入枫叶
            </Button>
            <Button
              disabled={busy}
              onClick={() => void submit("start_offline_refund")}
            >
              锁定并开始线下退款
            </Button>
          </>
        ) : (
          <>
            <Button
              primary
              disabled={busy}
              onClick={() =>
                void submit("complete_offline_refund", {
                  refundReference: reference,
                })
              }
            >
              登记退款凭证并结案
            </Button>
            <Button
              disabled={busy}
              onClick={() => {
                if (
                  confirm(
                    "仅在已核实尚未在支付网关发起退款（或网关明确拒退且资金未退回）时退回。确认退回待人工核对？",
                  )
                )
                  void submit("reopen_review");
              }}
            >
              核实未发起退款，退回待核对
            </Button>
          </>
        )}
      </div>
      <ErrorNotice error={error} />
    </Modal>
  );
}

const conflictReasons: Record<string, string> = {
  order_missing: "兑换记录不存在",
  channel_mismatch: "兑换记录属于其他渠道",
  amount_mismatch: "金额不符",
  currency_mismatch: "币种不符",
  trade_reused: "交易号已用于其他兑换记录",
  trade_mismatch: "兑换记录已绑定其他交易号",
};

export function PaymentConflicts() {
  const { data, error, reload } = useData("/api/admin/payment-conflicts");
  const [resolving, setResolving] = useState<RecordData | null>(null),
    [note, setNote] = useState(""),
    [reference, setReference] = useState(""),
    [message, setMessage] = useState("");
  const conflicts = array(data, "conflicts");
  return (
    <section className="mt24" aria-label="付款冲突记录">
      <h2>付款冲突记录</h2>
      <p className="muted mt8">
        验签通过但无法对应兑换记录的真实付款。请在支付网关退款后登记退款凭证结案；记录不会修改任何订单或枫叶。
      </p>
      <ErrorNotice error={error || message} />
      <div className="card flush mt16">
        <Table
          headers={["首次收到", "渠道", "兑换编号", "交易号", "金额", "原因", "次数", "状态", "操作"]}
          rows={conflicts.map((c) => [
            date(c.firstSeenAt),
            c.channelId,
            <span className="mono">{c.outTradeNo || "—"}</span>,
            <span className="mono">
              {c.tradeNo}
              {c.truncated ? "…（已截断）" : ""}
            </span>,
            exactYuan(c.amountCents) + (c.currency && c.currency !== "CNY" ? ` · ${c.currency}` : ""),
            conflictReasons[c.reason] || c.reason,
            String(c.count),
            <Badge tone={c.state === "open" ? "red" : "green"}>
              {c.state === "open" ? "待处理" : "已结案"}
            </Badge>,
            c.state === "open" ? (
              <Button
                onClick={() => {
                  setResolving(c);
                  setNote("");
                  setReference("");
                  setMessage("");
                }}
              >
                登记退款并结案
              </Button>
            ) : (
              c.refundReference || "—"
            ),
          ])}
        />
      </div>
      {resolving && (
        <Modal title="登记付款冲突退款" onClose={() => setResolving(null)}>
          <p className="mono">{resolving.tradeNo}</p>
          <Field
            label="处置备注（2–200 字）"
            value={note}
            onChange={(e) => setNote(e.target.value)}
          />
          <Field
            label="退款凭证 / 外部退款单号（4–128 字）"
            value={reference}
            onChange={(e) => setReference(e.target.value)}
          />
          <div className="actions mt16">
            <Button
              primary
              onClick={async () => {
                try {
                  await post(
                    `/api/admin/payment-conflicts/${resolving.id}/resolve`,
                    { note, refundReference: reference },
                  );
                  setResolving(null);
                  reload();
                } catch (e) {
                  setMessage((e as Error).message);
                }
              }}
            >
              确认结案
            </Button>
          </div>
          <ErrorNotice error={message} />
        </Modal>
      )}
    </section>
  );
}
