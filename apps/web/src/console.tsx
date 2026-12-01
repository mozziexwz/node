import React, { useEffect, useState } from "react";
import {
  BookOpen,
  Compass,
  Server,
  Route,
  RefreshCw,
  Clock,
  CreditCard,
  Wallet as WalletIcon,
  Ticket,
  Settings as SettingsIcon,
  Users,
  ShieldCheck,
  ChartNoAxesCombined,
  Activity,
  LogOut,
  Menu,
  X,
  Database,
  KeyRound,
  Package,
  FileText,
  Bell,
  Share2,
  FileSearch,
  MonitorDown,
  Laptop,
  Mail,
  Radar,
} from "lucide-react";
import { api, APIError, post, RecordData } from "./api";
import {
  Brand,
  Header,
  Button,
  Notice,
  Loading,
  Empty,
  useData,
  ErrorNotice,
  date,
} from "./ui";
import { AuthPage } from "./auth";
import { ToolPage, TasksPage } from "./tools";
import {
  RelayPage,
  RelayCodesPage,
  RelayCodeAudit,
  relayCodeFromURL,
} from "./relay-code";
import { Account, Wallet, Plans, Orders, Routes, Traffic } from "./business";
import {
  ResourcePage,
  CodesPage,
  Settings,
  AdminRules,
  EmailLog,
} from "./admin";
import { Articles, Tickets } from "./content";
import { AuditLog } from "./audit-log";
import { UsersPage } from "./users";
import { RouteBuilder } from "./tunnels";
import { Backups } from "./backups";
import { freeTools, navigationGroups } from "./navigation";
import { LauncherPage } from "./launcher";
import { LocalAppPage } from "./local-app";
import { Guide } from "./guide";
import { ProbePage } from "./probe";
import { paymentReturnOrder } from "./payment-return";
import { SiteSwitcher } from "./site-switcher";
const labels: Record<string, [string, typeof Server]> = {
  tutorials: ["公告/教程", BookOpen],
  home: ["使用指南", Compass],
  launcher: ["MSBOOST 启动器", MonitorDown],
  local: ["MSBOOST 本地版", Laptop],
  deploy: ["部署 MSBOOST", Server],
  relay: ["配置中转服务器", Route],
  codes: ["中转码管理", Share2],
  dd: ["DD 系统", RefreshCw],
  tasks: ["任务记录", Clock],
  plans: ["枫叶兑换", Package],
  wallet: ["我的枫叶", WalletIcon],
  orders: ["兑换记录", FileText],
  tickets: ["工单", Ticket],
  account: ["账户与邮箱验证", ShieldCheck],
  routes: ["中转线路", Route],
  traffic: ["流量统计", ChartNoAxesCombined],
  probe: ["探针", Radar],
  status: ["线路状态", Activity],
  users: ["用户管理", Users],
  agents: ["节点", Server],
  executors: ["控制执行机", Server],
  relayAudit: ["中转码审计", FileSearch],
  emailLog: ["邮件记录", Mail],
  audit: ["系统审计日志", FileSearch],
  cards: ["兑换码管理", CreditCard],
  invitations: ["邀请码管理", KeyRound],
  payments: ["兑换渠道", CreditCard],
  settings: ["系统设置", SettingsIcon],
  backups: ["备份与恢复", Database],
  rules: ["用户中转", Route],
  release: ["发布维护", Package],
};
// Administrators' overview; members get the guide instead.
// Money waiting on an administrator: paid_review, locked offline refunds and
// unbindable payments. Any of them turns the overview banner red.
export function overviewAttention(data: Record<string, any> | null): string {
  if (!data) return "";
  const parts: string[] = [];
  if (Number(data.paidReviewOrders) > 0)
    parts.push(`${data.paidReviewOrders} 笔待人工核对`);
  if (Number(data.refundPendingOrders) > 0)
    parts.push(`${data.refundPendingOrders} 笔线下退款处理中`);
  if (Number(data.openPaymentConflicts) > 0)
    parts.push(`${data.openPaymentConflicts} 条付款冲突待处理`);
  return parts.join("，");
}

const backupStatusLabels: Record<string, string> = {
  normal: "正常",
  warning: "接近内容预算",
  exceeded: "超过 100 MiB 硬上限",
};

export function Overview({ navigate }: { navigate: (v: string) => void }) {
  const { data, error } = useData("/api/admin/overview");
  const attention = overviewAttention(data);
  return (
    <>
      <Header title="运营概览" sub="查看免费工具、线路和系统的运行情况。" />
      <ErrorNotice error={error} />
      {attention && (
        <div className="mb16">
          <Notice tone="red">
            有异常付款需要处理：{attention}。{" "}
            <a href="#orders" onClick={() => navigate("orders")}>
              前往兑换记录管理
            </a>
          </Notice>
        </div>
      )}
      <div className="grid4">
        {[
          ["users", "注册用户", "人"],
          ["tasks", "任务", "次"],
          ["routes", "隧道", "条"],
          ["orders", "兑换记录", "笔"],
        ].map(([k, n, u]) => (
          <div className="card stat" key={k}>
            <div className="stat-top">{n}</div>
            <div className="stat-value">
              {data?.[k] ?? "—"}
              <span>{u}</span>
            </div>
          </div>
        ))}
      </div>
      <div className="grid4 mt24">
        {[
          ["activeMembers", "有效会员", "人"],
          ["openTickets", "未关闭工单", "个"],
          ["monthPaidOrders", "本月完成兑换", "笔"],
          ["monthPaidCents", "本月兑换枫叶", "个"],
        ].map(([k, n, u]) => (
          <div className="card stat" key={k}>
            <div className="stat-top">{n}</div>
            <div className="stat-value">
              {data?.[k] == null
                ? "—"
                : k === "monthPaidCents"
                  ? Math.trunc(Number(data[k]) / 100)
                  : data[k]}
              <span>{u}</span>
            </div>
            {k === "openTickets" && Number(data?.unreadTickets) > 0 && (
              <small>{data?.unreadTickets} 个有未读回复</small>
            )}
          </div>
        ))}
      </div>
      <div className="grid3 mt24">
        <div className="card stat">
          <div className="stat-top">节点在线</div>
          <div className="stat-value">
            {data ? `${data.onlineAgents ?? 0} / ${data.totalAgents ?? 0}` : "—"}
          </div>
        </div>
        <div className="card stat">
          <div className="stat-top">执行机在线</div>
          <div className="stat-value">
            {data
              ? `${data.onlineExecutors ?? 0} / ${data.totalExecutors ?? 0}`
              : "—"}
          </div>
        </div>
        <div className="card stat" aria-label="备份容量">
          <div className="stat-top">可恢复备份容量</div>
          <div className="stat-value">
            {data?.backupStatus ? `${data.backupUsedPercent}%` : "—"}
          </div>
          {data?.backupStatus ? (
            <small>
              {backupStatusLabels[data.backupStatus] || data.backupStatus} ·
              统计于 {date(data.backupEstimatedAt)}
            </small>
          ) : (
            <small>每小时统计一次，尚未统计</small>
          )}
        </div>
      </div>
      {data?.backupStatus && data.backupStatus !== "normal" && (
        <div className="mt16">
          <Notice tone="orange">
            可恢复备份容量{backupStatusLabels[data.backupStatus]}。请清理无用附件和记录；完整加密备份仍有
            100 MiB 硬上限，长期需推进关系表迁移。
          </Notice>
        </div>
      )}
      <div className="grid3 mt24">
        {["deploy", "relay", "dd"].map((k) => {
          const [n, I] = labels[k];
          return (
            <button
              key={k}
              className="card tool-card"
              onClick={() => navigate(k)}
            >
              <span className="tool-icon">
                <I size={24} />
              </span>
              <div>
                <h3>{n}</h3>
                <p>
                  {k === "deploy"
                    ? "安装节点并生成直连配置"
                    : k === "relay"
                      ? "导入 JSON，自动分配中转端口"
                      : "Debian 12 重装与参数保留"}
                </p>
              </div>
            </button>
          );
        })}
      </div>
      <div className="card mt24">
        <h3>首次配置</h3>
        <p className="muted mt8">
          添加控制执行机后即可使用在线工具。添加节点、隧道和权益后可提供捐赠权益中转服务。
        </p>
        <div className="actions mt16">
          {["executors", "agents", "routes", "plans", "settings"].map((k) => (
            <Button key={k} onClick={() => navigate(k)}>
              {k === "routes" ? "隧道" : labels[k][0]}
            </Button>
          ))}
        </div>
      </div>
    </>
  );
}
function Release() {
  const { data } = useData("/api/health");
  return (
    <>
      <Header title="发布维护" />
      <div className="card">
        <h3>当前服务版本 {data?.version || "—"}</h3>
        <p className="muted mt16">
          升级前请在备份页创建并下载加密备份，同时独立保管主密钥。使用项目提供的
          Compose 部署配置和固定版本镜像升级；现有数据卷会保留。
        </p>
        <Notice>
          客户节点安装、执行
          Agent、中转运行时和网站分别发布。本站升级不会自动重装客户 VPS。
        </Notice>
      </div>
    </>
  );
}
// Unknown or stale hashes fall back to the article page with the right role view.
function currentView() {
  const hash = location.hash.slice(1);
  if (hash && labels[hash]) return hash;
  return paymentReturnOrder() ? "orders" : "tutorials";
}
export default function App() {
  const [user, setUser] = useState<RecordData | null>(null),
    [settings, setSettings] = useState<RecordData>({}),
    [loading, setLoading] = useState(true),
    [error, setError] = useState(""),
    [view, setView] = useState(currentView),
    [drawer, setDrawer] = useState(false),
    [localApp, setLocalApp] = useState(false);
  async function refresh() {
    try {
      const [st, me, downloads] = await Promise.all([
        api("/api/settings"),
        api("/api/me").catch((e) => {
          if (e.status === 401) return null;
          throw e;
        }),
        // Only decides whether members see the MSBOOST Local menu item.
        api("/api/public/launcher").catch(() => null),
      ]);
      setSettings(st.settings || st);
      setUser(me?.user || null);
      setLocalApp(!!downloads?.localApp?.downloadUrl);
      setError("");
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  }
  useEffect(() => {
    void refresh();
    const h = () => setView(currentView());
    addEventListener("hashchange", h);
    return () => removeEventListener("hashchange", h);
  }, []);
  useEffect(() => {
    const close = (e: KeyboardEvent) => {
      if (e.key === "Escape") setDrawer(false);
    };
    addEventListener("keydown", close);
    return () => removeEventListener("keydown", close);
  }, []);
  function navigate(v: string) {
    location.hash = v;
    setView(v);
    setDrawer(false);
    scrollTo(0, 0);
  }
  const admin = user?.role === "admin";
  const nav = navigationGroups(
    admin,
    !!user && user.expiresAt > Date.now(),
    localApp,
  );
  if (loading) return <Loading />;
  if (error && !user)
    return (
      <div className="card" style={{ maxWidth: 600, margin: "80px auto" }}>
        <Brand />
        <div className="mt24">
          <Notice tone="red">无法连接 MSBOOST 服务：{error}</Notice>
        </div>
        <Button className="mt16" onClick={() => void refresh()}>
          重试
        </Button>
      </div>
    );
  if (!user)
    return (
      <AuthPage
        settings={settings}
        onLogin={() => {
          // A shared relay-code link opens the relay page after signing in;
          // a homepage link to a free tool, such as /#deploy, keeps its page.
          const requested = location.hash.slice(1);
          navigate(
            relayCodeFromURL()
              ? "relay"
              : paymentReturnOrder()
                ? "orders"
                : freeTools.includes(requested)
                  ? requested
                  : "tutorials",
          );
          void refresh();
        }}
      />
    );
  let page: React.ReactNode;
  switch (view) {
    case "home":
      page = admin ? (
        <Overview navigate={navigate} />
      ) : (
        <Guide navigate={navigate} />
      );
      break;
    case "tutorials":
      page = <Articles admin={admin} />;
      break;
    case "deploy":
    case "dd":
      page = (
        <ToolPage
          key={view}
          kind={view}
          user={user}
          settings={settings}
          onNavigate={navigate}
        />
      );
      break;
    case "launcher":
      page = <LauncherPage admin={admin} onNavigate={navigate} />;
      break;
    case "local":
      page = <LocalAppPage admin={admin} onNavigate={navigate} />;
      break;
    case "relay":
      page = (
        <RelayPage user={user} settings={settings} onNavigate={navigate} />
      );
      break;
    case "codes":
      page = (
        <RelayCodesPage user={user} settings={settings} onNavigate={navigate} />
      );
      break;
    case "relayAudit":
      page = admin ? <RelayCodeAudit /> : <Empty />;
      break;
    case "emailLog":
      page = admin ? <EmailLog /> : <Empty />;
      break;
    case "audit":
      page = admin ? <AuditLog /> : <Empty />;
      break;
    case "tasks":
      page = <TasksPage user={user} settings={settings} />;
      break;
    case "account":
      page = <Account user={user} onRefresh={() => void refresh()} />;
      break;
    case "plans":
      page = admin ? (
        <ResourcePage kind="plans" />
      ) : (
        <Plans user={user} onRefresh={() => void refresh()} />
      );
      break;
    case "wallet":
      page = <Wallet onRefresh={() => void refresh()} />;
      break;
    case "orders":
      page = (
        <Orders
          admin={admin}
          returnOrderID={paymentReturnOrder()}
          onPaid={() => void refresh()}
        />
      );
      break;
    case "tickets":
      page = <Tickets admin={admin} />;
      break;
    case "routes":
      page = admin ? <RouteBuilder /> : <Routes user={user} />;
      break;
    case "traffic":
    case "status":
      page = <Traffic status={view === "status"} />;
      break;
    case "probe":
      page = <ProbePage onNavigate={navigate} />;
      break;
    case "users":
      page = admin ? <UsersPage onRefresh={() => void refresh()} /> : <Empty />;
      break;
    case "executors":
    case "agents":
    case "payments":
      page = admin ? (
        <ResourcePage key={view} kind={view} />
      ) : (
        <Empty>此页面仅管理员可访问</Empty>
      );
      break;
    case "cards":
    case "invitations":
      page = admin ? (
        <CodesPage key={view} invitations={view === "invitations"} />
      ) : (
        <Empty />
      );
      break;
    case "settings":
      page = admin ? <Settings onRefresh={() => void refresh()} /> : <Empty />;
      break;
    case "backups":
      page = admin ? <Backups /> : <Empty />;
      break;
    case "rules":
      page = admin ? <AdminRules /> : <Empty />;
      break;
    case "release":
      page = admin ? <Release /> : <Empty />;
      break;
    default:
      page = <Articles admin={admin} />;
  }
  const title =
    admin && view === "home"
      ? "运营概览"
      : admin && view === "plans"
        ? "权益管理"
        : admin && view === "routes"
          ? "隧道"
          : admin && view === "tasks"
            ? "任务审计"
            : labels[view]?.[0] || labels.tutorials[0];
  return (
    <>
      {drawer && (
        <button
          className="drawer-backdrop"
          aria-label="关闭导航遮罩"
          onClick={() => setDrawer(false)}
        />
      )}
      <aside className={"sidebar " + (drawer ? "open" : "")}>
        <Button
          className="mobile-menu drawer-close"
          aria-label="关闭导航菜单"
          onClick={() => setDrawer(false)}
        >
          <X size={18} />
        </Button>
        <Brand />
        <div className="side-account">
          <span className="avatar">{admin ? "管" : "M"}</span>
          <div>
            <b>{user.email}</b>
            <small>
              {admin
                ? "管理员"
                : user.expiresAt > Date.now()
                  ? "权益用户"
                  : "注册用户"}
            </small>
          </div>
        </div>
        <nav className="side-nav" aria-label="主导航">
          {nav.map((group) => (
            <section
              className="nav-group"
              aria-label={group.title}
              key={group.title}
            >
              <h2 className="nav-group-title">{group.title}</h2>
              {group.items.map((k) => {
                const [n, I] = labels[k];
                const name =
                  admin && k === "routes"
                    ? "隧道"
                    : admin && k === "plans"
                      ? "权益管理"
                      : admin && k === "home"
                        ? "运营概览"
                        : admin && k === "tasks"
                          ? "任务审计"
                          : admin && k === "orders"
                            ? "兑换记录管理"
                            : n;
                return (
                  <button
                    key={k}
                    className={"nav-item " + (view === k ? "active" : "")}
                    aria-current={view === k ? "page" : undefined}
                    onClick={() => navigate(k)}
                  >
                    <I size={18} />
                    {name}
                  </button>
                );
              })}
            </section>
          ))}
        </nav>
        <div className="side-footer">
          <span>MSBOOST</span>
          <button
            onClick={async () => {
              try {
                await post("/api/auth/logout", {});
                setUser(null);
              } catch (e) {
                setError((e as Error).message);
              }
            }}
          >
            <LogOut size={14} /> 退出登录
          </button>
        </div>
      </aside>
      <div className="app-shell">
        <header className="topbar">
          <div className="flex">
            <Button
              className="mobile-menu"
              aria-label="展开导航菜单"
              aria-expanded={drawer}
              onClick={() => setDrawer(!drawer)}
            >
              <Menu size={20} />
            </Button>
            <div className="crumb">
              <span className="crumb-root">工作空间 /</span> <b>{title}</b>
            </div>
          </div>
          <div className="top-right">
            <SiteSwitcher current="console" />
            <TicketBell navigate={navigate} />
            <BadgeLabel user={user} />
            <button className="user-name" onClick={() => navigate("account")}>
              {user.email}
            </button>
          </div>
        </header>
        <main className="content">
          {!window.isSecureContext && (
            <Notice tone="orange">
              当前是明文 HTTP 调试连接。请勿填写真实 SSH
              密码、支付密钥或注册令牌；在线执行机与节点需要
              HTTPS，本机加密配置存储也需要安全连接。
            </Notice>
          )}
          {settings.maintenance && !admin && (
            <div className="mb16">
              <Notice tone="orange">
                站点正在维护，新任务暂时暂停，历史记录仍可查看。
              </Notice>
            </div>
          )}
          <ErrorNotice error={error} />
          {page}
          <footer className="footer">
            <span>© {new Date().getFullYear()} MSBOOST</span>
            <span>YOUR SERVER. YOUR ROUTE.</span>
          </footer>
        </main>
      </div>
    </>
  );
}
function TicketBell({ navigate }: { navigate: (view: string) => void }) {
  const [unread, setUnread] = useState(0);
  useEffect(() => {
    let stopped = false;
    const load = () => {
      api("/api/tickets")
        .then((d) => {
          if (!stopped) setUnread(Math.max(0, Number(d?.unreadCount) || 0));
        })
        .catch((e) => {
          // A signed-out session stays signed out: stop asking every 15
          // seconds; signing in again mounts a new bell.
          if (e instanceof APIError && e.status === 401) stop();
        });
    };
    // Hidden tabs stop polling and refresh once when they become visible again.
    const timer = window.setInterval(() => {
      if (!document.hidden) load();
    }, 15000);
    const visible = () => {
      if (!document.hidden) load();
    };
    function stop() {
      stopped = true;
      window.clearInterval(timer);
      window.removeEventListener("msboost:tickets-changed", load);
      document.removeEventListener("visibilitychange", visible);
    }
    window.addEventListener("msboost:tickets-changed", load);
    document.addEventListener("visibilitychange", visible);
    load();
    return stop;
  }, []);
  return (
    <button
      className={`ticket-bell ${unread > 0 ? "has-unread" : ""}`}
      aria-label={unread > 0 ? `工单消息，${unread}条未读` : "工单消息，无未读"}
      title={unread > 0 ? `${unread} 条未读工单消息` : "暂无未读工单消息"}
      onClick={() => navigate("tickets")}
    >
      <Bell size={19} fill={unread > 0 ? "currentColor" : "none"} />
      {unread > 0 && <span>{unread > 99 ? "99+" : unread}</span>}
    </button>
  );
}
function BadgeLabel({ user }: { user: RecordData }) {
  return (
    <span className="badge orange">
      {user.role === "admin"
        ? "管理员"
        : user.expiresAt > Date.now()
          ? `捐赠权益有效 · L${Math.min(3, Math.max(1, Number(user.level) || 1))}`
          : "免费工具"}
    </span>
  );
}
