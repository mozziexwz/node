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
            <span className="mono">{r.action}</span>,
            r.actor,
            <span className="mono">{r.object}</span>,
            r.note || "—",
          ])}
        />
      </div>
    </>
  );
}
