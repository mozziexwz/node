import { useEffect, useState } from "react";
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  Pencil,
  Plus,
  KeyRound,
  Trash2,
} from "lucide-react";
import { api, array, post, type RecordData } from "./api";
import { validateNewPassword } from "./auth-code";
import { clearPageFilter, peekPageFilter, setPageFilter } from "./navigation";
import {
  Header,
  Button,
  ConfirmModal,
  Field,
  Select,
  Notice,
  Modal,
  Badge,
  Check,
  ErrorNotice,
  AsyncForm,
  useData,
  date,
  gb,
  leaves,
} from "./ui";
import {
  remainingDays,
  seatConflict,
  sortedUsers,
  userDraft,
  userPatch,
  withSeatOverride,
  type UserDraft,
  type UserSortKey,
} from "./users-model";
import "./users.css";

export function UsersPage({
  onRefresh,
  onNavigate,
}: {
  onRefresh?: () => void;
  onNavigate?: (view: string) => void;
} = {}) {
  const { data, error, reload } = useData("/api/admin/users");
  const [search, setSearch] = useState(() => peekPageFilter("users")?.q || ""),
    [message, setMessage] = useState("");
  const [paymentFilter, setPaymentFilter] = useState("all"),
    [statusFilter, setStatusFilter] = useState("all"),
    [verifiedFilter, setVerifiedFilter] = useState("all");
  const [confirmAction, setConfirmAction] = useState<{
    title: string;
    message: string;
    confirmLabel: string;
    danger?: boolean;
    run: () => Promise<unknown>;
  } | null>(null);
  const [confirmBusy, setConfirmBusy] = useState(false);
  useEffect(() => {
    clearPageFilter("users");
  }, []);
  const [sort, setSort] = useState<{
    key: UserSortKey;
    direction: "asc" | "desc";
  }>({ key: "balanceCents", direction: "desc" });
  const [editing, setEditing] = useState<{
    user: RecordData | null;
    baseline: UserDraft;
    draft: UserDraft;
  } | null>(null);
  const [reset, setReset] = useState<RecordData | null>(null);
  // Set only after the server reported a full seat (409) for this edit.
  const [seatFull, setSeatFull] = useState(""),
    [forceSeats, setForceSeats] = useState(false);
  const now = Date.now(),
    users = sortedUsers(
      array(data, "users").filter(
        (u) =>
          String(u.email).toLowerCase().includes(search.trim().toLowerCase()) &&
          (paymentFilter === "all" ||
            String(u.onlinePaymentAllowed === true) === paymentFilter) &&
          (statusFilter === "all" || u.status === statusFilter) &&
          (verifiedFilter === "all" ||
            (verifiedFilter === "verified"
              ? !!u.emailVerifiedAt
              : !u.emailVerifiedAt)),
      ),
      sort.key,
      sort.direction,
      now,
    );
  function open(user: RecordData | null) {
    const draft = userDraft(user);
    setEditing({ user, baseline: { ...draft }, draft });
    setMessage("");
    setSeatFull("");
    setForceSeats(false);
  }
  function change(key: keyof UserDraft, value: string) {
    setEditing((current) =>
      current
        ? { ...current, draft: { ...current.draft, [key]: value } }
        : current,
    );
  }
  function refresh() {
    reload();
    onRefresh?.();
  }
  async function action(work: () => Promise<unknown>) {
    try {
      setMessage("");
      await work();
      refresh();
    } catch (e) {
      setMessage((e as Error).message);
    }
  }
  function sorting(key: UserSortKey, label: string) {
    const selected = sort.key === key;
    const Icon = selected
      ? sort.direction === "asc"
        ? ArrowUp
        : ArrowDown
      : ArrowUpDown;
    return (
      <th
        aria-sort={
          selected
            ? sort.direction === "asc"
              ? "ascending"
              : "descending"
            : "none"
        }
      >
        <button
          type="button"
          className="user-sort"
          onClick={() =>
            setSort({
              key,
              direction: selected && sort.direction === "desc" ? "asc" : "desc",
            })
          }
        >
          {label}
          <Icon size={14} />
        </button>
      </th>
    );
  }
  return (
    <>
      <Header title="用户管理" sub="管理账号、邮箱验证、枫叶与权益。">
        <Button primary onClick={() => open(null)}>
          <Plus size={16} />
          添加用户
        </Button>
      </Header>
      <ErrorNotice error={error || message} />
      <div className="card user-filter">
        <Field
          label="搜索用户"
          placeholder="输入 QQ 邮箱"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        <Select
          label="账号状态筛选"
          value={statusFilter}
          onChange={(e) => setStatusFilter(e.target.value)}
        >
          <option value="all">全部状态</option>
          <option value="active">正常</option>
          <option value="suspended">已暂停</option>
        </Select>
        <Select
          label="邮箱验证筛选"
          value={verifiedFilter}
          onChange={(e) => setVerifiedFilter(e.target.value)}
        >
          <option value="all">全部验证状态</option>
          <option value="verified">已验证</option>
          <option value="unverified">未验证</option>
        </Select>
        <Select
          label="在线支付筛选"
          value={paymentFilter}
          onChange={(e) => setPaymentFilter(e.target.value)}
        >
          <option value="all">全部用户</option>
          <option value="true">已开通在线支付</option>
          <option value="false">未开通在线支付</option>
        </Select>
        <span className="muted">{users.length} 位用户 · 点击表头可排序</span>
      </div>
      <div className="card flush mt16">
        <div className="table-wrap">
          <table className="users-table">
            <thead>
              <tr>
                <th>用户 / 注册时间</th>
                <th>邮箱验证</th>
                <th>在线支付</th>
                {sorting("balanceCents", "枫叶")}
                {sorting("days", "剩余天数")}
                <th>权益等级</th>
                {sorting("trafficTotal", "总流量（GB）")}
                {sorting("trafficUsed", "已用流量（GB）")}
                {sorting("rateMbps", "规则速率（Mbps）")}
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {users.map((u) => (
                <tr key={u.id}>
                  <td data-label="用户 / 注册时间">
                    <strong>{u.email}</strong>
                    <small>{date(u.createdAt)}</small>
                    {u.role === "admin" && <Badge>管理员</Badge>}
                  </td>
                  <td data-label="邮箱验证">
                    <Badge tone={u.emailVerifiedAt ? "green" : "orange"}>
                      {u.emailVerifiedAt ? "已验证" : "未验证"}
                    </Badge>
                    {!!u.emailVerifiedAt && (
                      <small>{date(u.emailVerifiedAt)}</small>
                    )}
                  </td>
                  <td data-label="在线支付">
                    <Badge tone={u.onlinePaymentAllowed ? "green" : "orange"}>
                      {u.onlinePaymentAllowed ? "已开通" : "未开通"}
                    </Badge>
                  </td>
                  <td data-label="枫叶">{leaves(u.balanceCents)}枫叶</td>
                  <td
                    data-label="剩余天数"
                    title={
                      u.expiresAt ? `到期：${date(u.expiresAt)}` : "尚未开通"
                    }
                  >
                    {remainingDays(u, now).toFixed(2)} 天
                  </td>
                  <td data-label="权益等级">{`L${Math.min(3, Math.max(1, Number(u.level) || 1))}`}</td>
                  <td data-label="总流量（GB）">{gb(u.trafficTotal)} GB</td>
                  <td data-label="已用流量（GB）">{gb(u.trafficUsed)} GB</td>
                  <td data-label="规则速率（Mbps）">{u.rateMbps || 1} Mbps</td>
                  <td data-label="状态">
                    <Badge tone={u.status === "active" ? "green" : "red"}>
                      {u.status === "active" ? "正常" : "已暂停"}
                    </Badge>
                  </td>
                  <td data-label="操作">
                    <div className="actions user-actions">
                      <Button className="small" onClick={() => open(u)}>
                        <Pencil size={14} />
                        编辑
                      </Button>
                      <Button
                        className="small"
                        onClick={() => {
                          setPageFilter("rules", { q: u.email });
                          if (onNavigate) onNavigate("rules");
                          else location.hash = "rules";
                        }}
                      >
                        查看中转
                      </Button>
                      <Button
                        className="small"
                        onClick={() => {
                          setPageFilter("orders", { q: u.email });
                          if (onNavigate) onNavigate("orders");
                          else location.hash = "orders";
                        }}
                      >
                        查看订单
                      </Button>
                      <Button
                        className="small"
                        onClick={() =>
                          setConfirmAction({
                            title:
                              u.status === "active" ? "确认暂停用户" : "确认恢复用户",
                            message:
                              u.status === "active"
                                ? `暂停用户 ${u.email}？该用户的登录会话将失效、待付在线单将被取消，且现有中转规则会请求暂停。`
                                : `恢复用户 ${u.email}？该用户将可以重新登录并使用有效权益。`,
                            confirmLabel:
                              u.status === "active" ? "确认暂停" : "确认恢复",
                            danger: u.status === "active",
                            run: () =>
                              post(
                                `/api/admin/users/${u.id}`,
                                {
                                  status:
                                    u.status === "active"
                                      ? "suspended"
                                      : "active",
                                },
                                "PATCH",
                              ),
                          })
                        }
                      >
                        {u.status === "active" ? "暂停" : "恢复"}
                      </Button>
                      <Button className="small" onClick={() => setReset(u)}>
                        <KeyRound size={14} />
                        重置密码
                      </Button>
                      <Button
                        className="small danger"
                        onClick={() =>
                          setConfirmAction({
                            title: "确认删除用户",
                            message: `删除用户 ${u.email}？账号与登录会话将移除，审计和财务记录保留。`,
                            confirmLabel: "确认删除",
                            danger: true,
                            run: () =>
                              api(`/api/admin/users/${u.id}`, {
                                method: "DELETE",
                              }),
                          })
                        }
                      >
                        <Trash2 size={14} />
                        删除
                      </Button>
                    </div>
                  </td>
                </tr>
              ))}
              {!users.length && (
                <tr>
                  <td colSpan={11}>
                    <div className="empty">没有符合条件的用户</div>
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
      </div>
      {editing && (
        <Modal
          title={editing.user ? `编辑用户 · ${editing.user.email}` : "添加用户"}
          onClose={() => setEditing(null)}
        >
          <AsyncForm
            onSubmit={async () => {
              if (editing.draft.password)
                validateNewPassword(
                  editing.draft.password,
                  editing.draft.password,
                  editing.draft.email,
                );
              const patch = withSeatOverride(
                userPatch(editing.user, editing.baseline, editing.draft),
                !!seatFull && forceSeats,
              );
              try {
                await post(
                  "/api/admin/users" +
                    (editing.user ? "/" + editing.user.id : ""),
                  patch,
                  editing.user ? "PATCH" : "POST",
                );
              } catch (e) {
                const conflict = seatConflict(e);
                if (conflict) setSeatFull(conflict);
                throw e;
              }
              setEditing(null);
              setSeatFull("");
              setForceSeats(false);
              refresh();
            }}
          >
            <div className="form-grid">
              <Field
                label="QQ 邮箱"
                type="email"
                value={editing.draft.email}
                onChange={(e) => change("email", e.target.value)}
                required
              />
              <Field
                label={editing.user ? "新密码（留空不修改）" : "密码"}
                type="password"
                value={editing.draft.password}
                onChange={(e) => change("password", e.target.value)}
                required={!editing.user}
                minLength={8}
                autoComplete="new-password"
              />
              <Select
                label="角色"
                value={editing.draft.role}
                onChange={(e) => change("role", e.target.value)}
              >
                <option value="member">普通用户</option>
                <option value="admin">管理员</option>
              </Select>
              <Select
                label="状态"
                value={editing.draft.status}
                onChange={(e) => change("status", e.target.value)}
              >
                <option value="active">正常</option>
                <option value="suspended">已暂停</option>
              </Select>
              <Select
                label="允许在线支付（支付宝／微信）"
                value={editing.draft.onlinePaymentAllowed}
                onChange={(e) => change("onlinePaymentAllowed", e.target.value)}
              >
                <option value="false">关闭</option>
                <option value="true">开启</option>
              </Select>
            </div>
            <p className="muted mt8">
              默认关闭。开启后可使用网站已启用的在线支付渠道，不影响枫叶兑换。撤销仅限制新下单，已创建订单仍按原规则结算。
            </p>
            {editing.user && (
              <div className="user-verification mt16">
                <span>当前邮箱</span>
                <Badge tone={editing.user.emailVerifiedAt ? "green" : "orange"}>
                  {editing.user.emailVerifiedAt ? "已验证" : "未验证"}
                </Badge>
                <small>
                  {editing.user.emailVerifiedAt
                    ? date(editing.user.emailVerifiedAt)
                    : "修改邮箱后需要重新验证"}
                </small>
              </div>
            )}
            <div className="form-grid mt16">
              <Select
                label="权益等级"
                value={editing.draft.level}
                onChange={(e) => change("level", e.target.value)}
              >
                <option value="1">L1</option>
                <option value="2">L2</option>
                <option value="3">L3</option>
              </Select>
              <Field
                label="枫叶"
                type="number"
                min="0"
                step="1"
                value={editing.draft.balance}
                onChange={(e) => change("balance", e.target.value)}
                required
              />
              <Field
                label="权益剩余天数"
                type="number"
                min="0"
                step="any"
                value={editing.draft.days}
                onChange={(e) => change("days", e.target.value)}
                hint={
                  editing.user?.expiresAt
                    ? `原到期时间：${date(editing.user.expiresAt)}；仅修改此项才重设到期时间。`
                    : "0 表示未开通；填写天数后从保存时开始计算。"
                }
                required
              />
              <Field
                label="总流量（GB）"
                type="number"
                min="0"
                step="any"
                value={editing.draft.total}
                onChange={(e) => change("total", e.target.value)}
                required
              />
              <Field
                label="已用流量（GB）"
                type="number"
                min="0"
                step="any"
                value={editing.draft.used}
                onChange={(e) => change("used", e.target.value)}
                hint="设为 0 保存时，将同步重置该用户所有线路的已用上行、下行流量计数。"
                required
              />
              <Field
                label="每条规则速率（Mbps）"
                type="number"
                min="1"
                max="1000000"
                step="1"
                value={editing.draft.rate}
                onChange={(e) => change("rate", e.target.value)}
                required
              />
              <Field
                label="调整原因"
                value={editing.draft.reason}
                onChange={(e) => change("reason", e.target.value)}
                hint="调整枫叶时必填，会写入枫叶明细。"
              />
            </div>
            <Notice>
              枫叶以整数、流量以十进制 GB 输入。手动添加用户不会自动验证邮箱。
            </Notice>
            {seatFull && (
              <div className="mt16" role="group" aria-label="席位不足">
                <Notice tone="orange">{seatFull}</Notice>
                <Check
                  checked={forceSeats}
                  onChange={(e) => setForceSeats(e.target.checked)}
                  label="超额保存（须填写调整原因；同权益部分已获配的待付订单可能转为等待空位）"
                />
              </div>
            )}
          </AsyncForm>
        </Modal>
      )}
      {reset && (
        <Modal
          title={`重置密码 · ${reset.email}`}
          onClose={() => setReset(null)}
        >
          <AsyncForm
            label="重置密码"
            onSubmit={async (f) => {
              const password = String(f.get("password"));
              validateNewPassword(password, password, reset.email);
              await post(`/api/admin/users/${reset.id}/password`, {
                password,
                reason: f.get("reason"),
              });
              setReset(null);
              refresh();
            }}
          >
            <Field
              label="新密码"
              name="password"
              type="password"
              minLength={8}
              required
              autoComplete="new-password"
              hint="至少 8 个字符、不超过 72 字节、不能与邮箱或邮箱前缀相同、不能包含连续 6 位或更多数字。"
            />
            <Field label="原因" name="reason" defaultValue="管理员重置密码" />
            <Notice>保存后该用户的现有登录会话将失效。</Notice>
          </AsyncForm>
        </Modal>
      )}
      {confirmAction && (
        <ConfirmModal
          title={confirmAction.title}
          message={confirmAction.message}
          confirmLabel={confirmAction.confirmLabel}
          danger={confirmAction.danger}
          busy={confirmBusy}
          onClose={() => {
            if (!confirmBusy) setConfirmAction(null);
          }}
          onConfirm={async () => {
            setConfirmBusy(true);
            try {
              await action(confirmAction.run);
              setConfirmAction(null);
            } finally {
              setConfirmBusy(false);
            }
          }}
        />
      )}
    </>
  );
}
