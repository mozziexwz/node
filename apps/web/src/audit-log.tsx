import { useEffect, useState } from "react";
import { array } from "./api";
import { Badge, Button, ErrorNotice, Header, Notice, Table, date, useData } from "./ui";

const sources: [string, string][] = [
  ["all", "全部来源"],
  ["identity", "账号与设置"],
  ["commerce", "权益与兑换"],
  ["content", "内容与工单"],
];

const sourceLabels: Record<string, string> = {
  identity: "账号与设置",
  commerce: "权益与兑换",
  content: "内容与工单",
};

const actionLabels: Record<string, string> = {
  "user.save": "修改用户资料/权益",
  "user.save.force_exceed_seats": "超席位保存用户权益",
  "user.delete": "删除用户账号",
  "user.online_payment.update": "变更在线支付权限",
  "password.recovery.delivery.failed": "找回密码发信失败",
  "executor.revoke": "紧急撤销执行机凭据",
  "agent_upgrade.start": "发起 Agent 一键升级",
  "agent_upgrade.cancel": "取消 Agent 一键升级",
  "agent_upgrade.resolve": "人工核实解除升级阻塞",
  "agent_upgrade.batch": "发起 Agent 批量顺序升级",
  "agent_upgrade.batch_confirm": "人工确认批次节点已升级",
  "agent_upgrade.batch_resume": "继续 Agent 批量顺序升级",
  "agent_upgrade.batch_cancel": "取消 Agent 批量顺序升级",
  "agent_upgrade.result": "Agent 升级终态回报",
  "relay_route.front_sources": "切换前置入口源 IP 策略",
  "relay_route.hop_sources": "切换跳间源 IP 策略",
  "route.purge_rules": "下线隧道并撤销规则",
  "relay_rule.pause": "暂停用户中转规则",
  "relay_rule.resume": "恢复用户中转规则",
  "relay_rule.delete": "撤销用户中转规则",
  "relay.recovery.prepare": "准备中转灾备恢复计划",
  "relay.recovery.finalize": "完成中转灾备恢复",
  "order.resolve.fulfill": "人工补发异常兑换记录",
  "order.resolve.fulfill.force_exceed_seats": "超席位人工补发兑换记录",
  "order.resolve.credit_wallet": "异常付款转入枫叶余额",
  "order.resolve.start_refund": "发起线下退款流程",
  "order.resolve.complete_refund": "完成线下退款",
  "order.resolve.reopen_review": "重新打开异常付款核对",
  "backup.disaster_restore": "执行整站灾备离线恢复",
  "attachment.delete": "删除文章附件",
};

// One audit row from any of the three audit collections, whose field names
// differ slightly (actor/userId, target/objectId, reason/note).
export function auditRow(e: Record<string, any>) {
  return {
    at: Number(e.createdAt) || 0,
    source: String(e.source || ""),
    action: String(e.action || ""),
    actor: String(e.actorEmail || e.actor || e.userId || "—"),
    object: String(e.target || e.objectId || "—"),
    note: String(e.reason || e.note || ""),
  };
}

export function AuditLog() {
  const [source, setSource] = useState("all"),
    [search, setSearch] = useState(""),
    [q, setQ] = useState("");
  useEffect(() => {
    const timer = setTimeout(() => setQ(search.trim()), 300);
    return () => clearTimeout(timer);
  }, [search]);
  const params = new URLSearchParams({ limit: "500", source });
  if (q) params.set("q", q);
  const { data, error, loading, reload } = useData(`/api/admin/audit?${params}`);
  const rows = array(data, "events").map(auditRow);
  return (
    <>
      <Header
        title="系统审计日志"
        sub="管理员与系统对账号、权益、兑换、付款处置、内容和设置的操作记录，按时间从新到旧。"
      >
        <Button onClick={reload}>刷新</Button>
      </Header>
      <ErrorNotice error={error} />
      <div className="mb16">
        <Notice>
          审计记录随业务状态保存，每类最多保留约 5000 条，更早的记录自动删除。记录不含密码、密钥或支付签名。
        </Notice>
      </div>
      <div className="filterbar">
        <input
          type="search"
          aria-label="搜索动作、操作者或对象"
          placeholder="动作 / 操作者邮箱 / 对象 ID"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        <select
          aria-label="按来源筛选"
          value={source}
          onChange={(e) => setSource(e.target.value)}
        >
          {sources.map(([value, label]) => (
            <option key={value} value={value}>
              {label}
            </option>
          ))}
        </select>
        {data && (
          <span className="muted">
            共 {Number(data.total) || 0} 条，显示最近 {rows.length} 条
          </span>
        )}
      </div>
      <div className="card flush mt16">
        <Table
          loading={loading}
          error={error}
          headers={["时间", "来源", "动作", "操作者", "对象", "说明"]}
          rows={rows.map((r) => [
            date(r.at),
            <Badge>{sourceLabels[r.source] || r.source || "—"}</Badge>,
            <div>
              {actionLabels[r.action] && <strong>{actionLabels[r.action]}</strong>}
              <small className="mono">{r.action}</small>
            </div>,
            r.actor,
            <span className="mono">{r.object}</span>,
            r.note || "—",
          ])}
        />
      </div>
    </>
  );
}
