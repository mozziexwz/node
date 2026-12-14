import { useEffect, useRef, useState } from "react";
import { api, RecordData } from "./api";
import { Button, ErrorNotice, leaves, Notice, date } from "./ui";

// This is only an order selector. No payment status or signature from the
// browser URL is trusted; the authenticated order API owns the result.
export function paymentReturnOrder(search = location.search): string | null {
  const values = new URLSearchParams(search).getAll("order");
  return values.length === 1 && /^[A-Za-z0-9_-]{1,128}$/.test(values[0])
    ? values[0]
    : null;
}

// Removes the payment return query parameters from the address bar via
// replaceState once the return result has settled or the user moves away.
export function clearPaymentReturnQuery() {
  try {
    const params = new URLSearchParams(location.search);
    if (!params.has("order")) return;
    params.delete("order");
    params.delete("trade_status");
    params.delete("state");
    params.delete("sign");
    const nextSearch = params.toString();
    history.replaceState(
      null,
      "",
      location.pathname + (nextSearch ? `?${nextSearch}` : "") + location.hash,
    );
  } catch {
    // Ignore history API restrictions in synthetic or restricted contexts.
  }
}

// One vocabulary for every place that shows an order state. A refunded order
// says how the money went back; both refund outcomes are final.
export function orderStateLabel(order: RecordData): string {
  if (order.state === "refunded")
    return order.resolution === "credited_wallet"
      ? "已转入枫叶"
      : "已线下退款";
  return (
    (
      {
        paid: "兑换成功，权益已生效",
        fulfilled: "兑换成功，权益已生效",
        pending: "等待兑换结果",
        paid_review: "兑换结果待人工核对",
        refund_pending: "退款处理中",
        expired: "兑换记录已过期",
        cancelled: "兑换记录已取消",
      } as Record<string, string>
    )[order.state] || "状态待核对"
  );
}

// Both "paid" and "fulfilled" mean the entitlement was granted.
export function orderSucceeded(order: RecordData): boolean {
  return order.state === "paid" || order.state === "fulfilled";
}

export function PaymentReturn({
  orderID,
  onPaid,
  onOrder,
  onDismiss,
}: {
  orderID: string;
  onPaid?: () => void;
  onOrder?: (order: RecordData) => void;
  onDismiss?: () => void;
}) {
  const [receivedOrder, setOrder] = useState<RecordData | null>(null),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [stopped, setStopped] = useState(false),
    [revision, setRevision] = useState(0);
  const order = receivedOrder?.id === orderID ? receivedOrder : null;
  const terminal = !!order && order.state !== "pending";
  const paidHandler = useRef(onPaid),
    notifiedOrderID = useRef<string | null>(null);
  const orderHandler = useRef(onOrder);
  paidHandler.current = onPaid;
  orderHandler.current = onOrder;
  useEffect(() => {
    if (!terminal) return;
    const timer = setTimeout(() => clearPaymentReturnQuery(), 1500);
    return () => clearTimeout(timer);
  }, [terminal, orderID]);
  useEffect(() => {
    let active = true,
      timer: ReturnType<typeof setTimeout> | undefined,
      controller: AbortController | undefined;
    let attempts = 0;
    setError("");
    setStopped(false);
    async function check() {
      setBusy(true);
      controller = new AbortController();
      const requestController = controller;
      const timeout = setTimeout(() => requestController.abort(), 10000);
      try {
        const result = await api<RecordData>(
          `/api/orders/${encodeURIComponent(orderID)}`,
          { signal: requestController.signal },
        );
        if (!active) return;
        if (result.id !== orderID)
          throw new Error("兑换记录响应不匹配，请重新刷新");
        setOrder(result);
        orderHandler.current?.(result);
        setError("");
        if (orderSucceeded(result) && notifiedOrderID.current !== orderID) {
          notifiedOrderID.current = orderID;
          paidHandler.current?.();
        }
        // At most one minute of polling per entry/manual refresh; stop on
        // terminal state or any error rather than retrying forever.
        if (result.state === "pending" && ++attempts < 13) {
          timer = setTimeout(() => void check(), 5000);
        } else if (result.state === "pending") {
          setStopped(true);
        }
      } catch (e) {
        if (active) {
          // A passing network hiccup keeps the order already shown; the
          // error says the latest check failed.
          setError(
            requestController.signal.aborted
              ? "兑换记录查询超时，请手动刷新"
              : (e as Error).message,
          );
        }
      } finally {
        clearTimeout(timeout);
        if (active) setBusy(false);
      }
    }
    void check();
    return () => {
      active = false;
      clearTimeout(timer);
      controller?.abort();
    };
  }, [orderID, revision]);
  return (
    <section
      className="card"
      style={{ marginBottom: 24 }}
      aria-label="兑换返回结果"
    >
      <h2>兑换返回结果</h2>
      <p className="muted mt8">
        返回兑换页面不代表兑换成功，以下结果仅来自本人兑换记录的服务端记录。
      </p>
      <p className="mono mt16" style={{ overflowWrap: "anywhere" }}>
        兑换编号：{orderID}
      </p>
      <ErrorNotice error={error} />
      {order ? (
        <>
          <p className="mt16">
            {order.plan?.name} · {leaves(order.amountCents)}枫叶
          </p>
          <Notice tone={orderSucceeded(order) ? "green" : "orange"}>
            {orderStateLabel(order)}
            {order.reviewReason && <p>{order.reviewReason}</p>}
            {order.state === "pending" && order.seatWaitlisted && (
              <p>
                名额调整，正在等待空位；原截止时间 {date(order.expiresAt)}。
                可在兑换记录中取消，或稍后刷新，递补后恢复支付入口。
              </p>
            )}
            {order.state === "pending" && !order.seatWaitlisted && (
              <p>
                原订单处理中，将于 {date(order.expiresAt)}{" "}
                到期；处理完成或到期后可再次兑换。
              </p>
            )}
          </Notice>
          {["pending", "paid_review", "expired"].includes(order.state) && (
            <p className="muted mt8">
              若已扣款，请勿重复付款。可以刷新等待通知，或在工单中提供兑换编号请管理员核对。
            </p>
          )}
        </>
      ) : (
        !error && <p className="mt16">正在查询兑换状态…</p>
      )}
      {stopped && (
        <p className="muted mt8">
          本轮自动查询已结束，可手动刷新；这不会主动向支付平台查单。
        </p>
      )}
      <div className="actions mt16">
        <Button
          disabled={busy}
          onClick={() => setRevision((v) => v + 1)}
        >
          {busy ? "正在查询…" : "刷新兑换状态"}
        </Button>
        {onDismiss && terminal && (
          <Button
            onClick={() => {
              clearPaymentReturnQuery();
              onDismiss();
            }}
          >
            关闭提示
          </Button>
        )}
      </div>
    </section>
  );
}
