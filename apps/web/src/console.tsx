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
  Search,
} from "lucide-react";
import { api, APIError, post, RecordData } from "./api";
import {
  Brand,
  Header,
  Button,
  Notice,
  Modal,
  Loading,
  Empty,
  useData,
  useVisibleInterval,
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
import {
  freeTools,
  navigationGroups,
  peekPageFilter,
  setPageFilter,
} from "./navigation";
import { LauncherPage } from "./launcher";
import { LocalAppPage } from "./local-app";
import { Guide } from "./guide";
import { ProbePage } from "./probe";
import {
  clearPaymentReturnQuery,
  paymentReturnOrder,
} from "./payment-return";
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

export function Overview({
  navigate,
  sharedOverview,
}: {
  navigate: (v: string) => void;
  sharedOverview?: { data: RecordData | null; error: string };
}) {
  const own = useData(sharedOverview ? "" : "/api/admin/overview");
  const data = sharedOverview ? sharedOverview.data : own.data;
  const error = sharedOverview ? sharedOverview.error : own.error;
  const attention = overviewAttention(data);
  const abnormalAgents = Number(data?.abnormalAgents) || 0;
  const legacyTunnels = Number(data?.legacyBillingTunnels) || 0;
  const unreadTickets = Number(data?.unreadTickets) || 0;
  const hasOpsAlerts =
    abnormalAgents > 0 || legacyTunnels > 0 || unreadTickets > 0;
  return (
    <>
      <Header title="运营概览" sub="查看免费工具、线路和系统的运行情况。" />
      <ErrorNotice error={error} />
      {attention && (
        <div className="mb16">
          <Notice tone="red">
            有异常付款需要处理：{attention}。{" "}
            <a
              href="#orders"
              onClick={(e) => {
                e.preventDefault();
                navigate("orders");
              }}
            >
              前往兑换记录管理
            </a>
          </Notice>
        </div>
      )}
      {hasOpsAlerts && (
        <div className="mb16">
          <Notice tone="orange">
            <div className="flex wrap gap8">
              <span>运行待关注：</span>
              {abnormalAgents > 0 && (
                <Button className="small" onClick={() => navigate("agents")}>
                  {abnormalAgents} 台异常节点
                </Button>
              )}
              {legacyTunnels > 0 && (
                <Button className="small" onClick={() => navigate("routes")}>
                  {legacyTunnels} 条隧道含旧入口计费规则
                </Button>
              )}
              {unreadTickets > 0 && (
                <Button className="small" onClick={() => navigate("tickets")}>
                  {unreadTickets} 个未读工单
                </Button>
              )}
            </div>
          </Notice>
        </div>
      )}
      <div className="grid4">
        {[
          ["users", "注册用户", "人", "users"],
          ["tasks", "任务", "次", "tasks"],
          ["routes", "隧道", "条", "routes"],
          ["orders", "兑换记录", "笔", "orders"],
        ].map(([k, n, u, dest]) => (
          <button
            type="button"
            className="card stat clickable"
            key={k}
            onClick={() => navigate(dest)}
          >
            <div className="stat-top">{n}</div>
            <div className="stat-value">
              {data?.[k] ?? "—"}
              <span>{u}</span>
            </div>
          </button>
        ))}
      </div>
      <div className="grid4 mt24">
        {[
          ["activeMembers", "有效会员", "人", "users"],
          ["openTickets", "未关闭工单", "个", "tickets"],
          ["monthPaidOrders", "本月完成兑换", "笔", "orders"],
          ["monthPaidCents", "本月兑换枫叶", "个", "orders"],
        ].map(([k, n, u, dest]) => (
          <button
            type="button"
            className="card stat clickable"
            key={k}
            onClick={() => navigate(dest)}
          >
            <div className="stat-top">{n}</div>
            <div className="stat-value">
              {data?.[k] == null
                ? "—"
                : k === "monthPaidCents"
                  ? Math.trunc(Number(data[k]) / 100)
                  : data[k]}
              <span>{u}</span>
            </div>
            {k === "openTickets" && unreadTickets > 0 && (
              <small>{unreadTickets} 个有未读回复</small>
            )}
          </button>
        ))}
      </div>
      <div className="grid3 mt24">
        <button
          type="button"
          className="card stat clickable"
          onClick={() => navigate("agents")}
        >
          <div className="stat-top">节点在线</div>
          <div className="stat-value">
            {data ? `${data.onlineAgents ?? 0} / ${data.totalAgents ?? 0}` : "—"}
          </div>
          {abnormalAgents > 0 && (
            <small className="red">{abnormalAgents} 台异常或计量降级</small>
          )}
        </button>
        <button
          type="button"
          className="card stat clickable"
          onClick={() => navigate("executors")}
        >
          <div className="stat-top">执行机在线</div>
          <div className="stat-value">
            {data
              ? `${data.onlineExecutors ?? 0} / ${data.totalExecutors ?? 0}`
              : "—"}
          </div>
        </button>
        <button
          type="button"
          className="card stat clickable"
          aria-label="备份容量"
          onClick={() => navigate("backups")}
        >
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
        </button>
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
    [viewNonce, setViewNonce] = useState(0),
    [drawer, setDrawer] = useState(false),
    [localApp, setLocalApp] = useState(false),
    [cmdkOpen, setCmdkOpen] = useState(false),
    [ticketUnread, setTicketUnread] = useState(0),
    [overviewData, setOverviewData] = useState<RecordData | null>(null),
    [overviewError, setOverviewError] = useState(""),
    [returnOrderID, setReturnOrderID] = useState<string | null>(() =>
      paymentReturnOrder(),
    );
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
  const admin = user?.role === "admin";
  function loadAdminOverview() {
    if (!admin) return;
    api("/api/admin/overview")
      .then((d) => {
        setOverviewData(d);
        setOverviewError("");
      })
      .catch((e) => {
        if (e instanceof APIError && (e.status === 401 || e.status === 403))
          return;
        setOverviewError((e as Error).message);
      });
  }
  useEffect(() => {
    void refresh();
    const h = () => setView(currentView());
    addEventListener("hashchange", h);
    return () => removeEventListener("hashchange", h);
  }, []);
  useEffect(() => {
    if (admin) loadAdminOverview();
    else {
      setOverviewData(null);
      setOverviewError("");
    }
  }, [admin]);
  useEffect(() => {
    if (!user) return;
    try {
      sessionStorage.setItem("msboost.lastView", view);
    } catch {
      // Ignore storage access errors in restricted contexts.
    }
  }, [user, view]);
  useVisibleInterval(loadAdminOverview, admin ? 60000 : null);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setDrawer(false);
        return;
      }
      if (admin && (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") {
        const target = e.target as HTMLElement | null;
        const tag = target?.tagName || "";
        if (
          tag === "INPUT" ||
          tag === "TEXTAREA" ||
          tag === "SELECT" ||
          target?.isContentEditable
        )
          return;
        e.preventDefault();
        setCmdkOpen((open) => !open);
      }
    };
    addEventListener("keydown", onKey);
    return () => removeEventListener("keydown", onKey);
  }, [admin]);
  function navigate(v: string) {
    if (v !== "orders") {
      clearPaymentReturnQuery();
      setReturnOrderID(null);
    } else {
      const fromURL = paymentReturnOrder();
      if (fromURL) setReturnOrderID(fromURL);
    }
    location.hash = v;
    if (v === view && peekPageFilter(v)) {
      setViewNonce((n) => n + 1);
    }
    setView(v);
    setDrawer(false);
    scrollTo(0, 0);
  }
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
          // Preserve a valid console hash across session-expiry re-login or
          // deep links; a fresh unauthenticated visit to #home still lands on
          // tutorials as before, and shared relay-code / payment-return links
          // take precedence.
          const requested = location.hash.slice(1);
          let lastView = "";
          try {
            lastView = sessionStorage.getItem("msboost.lastView") || "";
          } catch {
            lastView = "";
          }
          const keepRequested =
            !!requested &&
            (!!labels[requested] || freeTools.includes(requested)) &&
            (requested !== "home" || lastView === "home");
          navigate(
            relayCodeFromURL()
              ? "relay"
              : paymentReturnOrder()
                ? "orders"
                : keepRequested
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
        <Overview
          navigate={navigate}
          sharedOverview={{ data: overviewData, error: overviewError }}
        />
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
        <ResourcePage kind="plans" onNavigate={navigate} />
      ) : (
        <Plans
          user={user}
          onRefresh={() => void refresh()}
          onNavigate={navigate}
        />
      );
      break;
    case "wallet":
      page = (
        <Wallet onRefresh={() => void refresh()} onNavigate={navigate} />
      );
      break;
    case "orders":
      page = (
        <Orders
          admin={admin}
          returnOrderID={returnOrderID}
          onPaid={() => void refresh()}
          onDismissReturn={() => {
            clearPaymentReturnQuery();
            setReturnOrderID(null);
          }}
        />
      );
      break;
    case "tickets":
      page = <Tickets admin={admin} />;
      break;
    case "routes":
      page = admin ? (
        <RouteBuilder />
      ) : (
        <Routes user={user} onNavigate={navigate} onRefresh={() => void refresh()} />
      );
      break;
    case "traffic":
    case "status":
      page = <Traffic status={view === "status"} />;
      break;
    case "probe":
      page = <ProbePage onNavigate={navigate} />;
      break;
    case "users":
      page = admin ? (
        <UsersPage onRefresh={() => void refresh()} onNavigate={navigate} />
      ) : (
        <Empty />
      );
      break;
    case "executors":
    case "agents":
    case "payments":
      page = admin ? (
        <ResourcePage key={view} kind={view} onNavigate={navigate} />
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
                const navBadge = (() => {
                  if (k === "tickets" && ticketUnread > 0)
                    return {
                      text: ticketUnread > 99 ? "99+" : String(ticketUnread),
                      aria: `${ticketUnread} 条未读工单`,
                      cls: "solid",
                    };
                  if (!admin || !overviewData) return null;
                  if (k === "agents" && Number(overviewData.abnormalAgents) > 0)
                    return {
                      text: `${overviewData.abnormalAgents} 异常`,
                      aria: `${overviewData.abnormalAgents} 台异常节点`,
                      cls: "danger",
                    };
                  if (
                    k === "routes" &&
                    Number(overviewData.legacyBillingTunnels) > 0
                  )
                    return {
                      text: `${overviewData.legacyBillingTunnels} 旧规则`,
                      aria: `${overviewData.legacyBillingTunnels} 条隧道含旧入口计费规则`,
                      cls: "",
                    };
                  const pendingOrders =
                    (Number(overviewData.paidReviewOrders) || 0) +
                    (Number(overviewData.openPaymentConflicts) || 0) +
                    (Number(overviewData.refundPendingOrders) || 0);
                  if (k === "orders" && pendingOrders > 0)
                    return {
                      text: `${pendingOrders} 待核对`,
                      aria: `${pendingOrders} 条待处理异常兑换记录`,
                      cls: "danger",
                    };
                  return null;
                })();
                return (
                  <button
                    key={k}
                    className={"nav-item " + (view === k ? "active" : "")}
                    aria-current={view === k ? "page" : undefined}
                    onClick={() => navigate(k)}
                  >
                    <I size={18} />
                    {name}
                    {navBadge && (
                      <span
                        className={`nav-badge ${navBadge.cls}`.trim()}
                        aria-label={navBadge.aria}
                      >
                        {navBadge.text}
                      </span>
                    )}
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
                try {
                  sessionStorage.removeItem("msboost.lastView");
                } catch {}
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
            {admin && (
              <button
                type="button"
                className="cmdk-trigger"
                aria-label="全局快捷搜索"
                title="快速定位用户、订单、规则、节点、隧道或工单 (Ctrl+K)"
                onClick={() => setCmdkOpen(true)}
              >
                <Search size={14} />
                <span>速搜…</span>
                <kbd>Ctrl+K</kbd>
              </button>
            )}
            <SiteSwitcher current="console" />
            <TicketBell navigate={navigate} onCount={setTicketUnread} />
            <BadgeLabel user={user} />
            <button className="user-name" onClick={() => navigate("account")}>
              {user.email}
            </button>
          </div>
        </header>
        <div className="mobile-quickbar" aria-label="快捷切换">
          {(admin
            ? [
                ["home", "概览"],
                ["agents", "节点"],
                ["routes", "隧道"],
                ["rules", "中转"],
                ["orders", "订单"],
                ["users", "用户"],
                ["tickets", "工单"],
              ]
            : [
                ["home", "指南"],
                ...(user.expiresAt > Date.now() ? [["routes", "中转线路"]] : []),
                ["deploy", "部署"],
                ["relay", "自备中转"],
                ["tickets", "工单"],
              ]
          ).map(([k, label]) => (
            <Button
              key={k}
              className="small"
              primary={view === k}
              onClick={() => navigate(k)}
            >
              {label}
            </Button>
          ))}
        </div>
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
          <React.Fragment key={`${view}:${viewNonce}`}>{page}</React.Fragment>
          <footer className="footer">
            <span>© {new Date().getFullYear()} MSBOOST</span>
            <span>YOUR SERVER. YOUR ROUTE.</span>
          </footer>
        </main>
      </div>
      {admin && cmdkOpen && (
        <AdminCommandPalette
          onClose={() => setCmdkOpen(false)}
          onSelect={(item) => {
            setCmdkOpen(false);
            if (item.query) setPageFilter(item.view, { q: item.query });
            navigate(item.view);
          }}
        />
      )}
    </>
  );
}
const searchGroupLabels: [string, string][] = [
  ["users", "用户"],
  ["orders", "兑换记录"],
  ["rules", "用户中转"],
  ["agents", "节点"],
  ["routes", "隧道"],
  ["tickets", "工单"],
];
export function AdminCommandPalette({
  onClose,
  onSelect,
}: {
  onClose: () => void;
  onSelect: (item: RecordData) => void;
}) {
  const [query, setQuery] = useState(""),
    [groups, setGroups] = useState<Record<string, RecordData[]>>({}),
    [loading, setLoading] = useState(false),
    [error, setError] = useState(""),
    [activeIndex, setActiveIndex] = useState(0);
  const flatItems: RecordData[] = searchGroupLabels.flatMap(([k, title]) =>
    (groups[k] || []).map((item: RecordData) => ({
      ...item,
      groupTitle: title,
    })),
  );
  useEffect(() => {
    const trimmed = query.trim();
    if (trimmed.length < 2) {
      setGroups({});
      setError("");
      setLoading(false);
      return;
    }
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      setLoading(true);
      setError("");
      try {
        const res = await api<RecordData>(
          `/api/admin/search?q=${encodeURIComponent(trimmed)}`,
          { signal: controller.signal },
        );
        if (!controller.signal.aborted) {
          setGroups(res.groups || {});
          setActiveIndex(0);
        }
      } catch (e) {
        if (!controller.signal.aborted) setError((e as Error).message);
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    }, 250);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [query]);
  return (
    <Modal title="全局快捷搜索" onClose={onClose}>
      <input
        className="cmdk-input"
        type="search"
        aria-label="全局搜索关键词"
        placeholder="输入至少 2 个字符：邮箱 / 订单号 / 规则 ID / 节点名 / 隧道 / 工单…"
        value={query}
        autoFocus
        onChange={(e) => setQuery(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown") {
            e.preventDefault();
            setActiveIndex((i) =>
              flatItems.length ? (i + 1) % flatItems.length : 0,
            );
          } else if (e.key === "ArrowUp") {
            e.preventDefault();
            setActiveIndex((i) =>
              flatItems.length
                ? (i - 1 + flatItems.length) % flatItems.length
                : 0,
            );
          } else if (e.key === "Enter" && flatItems[activeIndex]) {
            e.preventDefault();
            onSelect(flatItems[activeIndex]);
          }
        }}
      />
      <ErrorNotice error={error} />
      <div className="cmdk-list" role="listbox" aria-label="快捷搜索结果">
        {query.trim().length < 2 ? (
          <p className="muted mt8">
            输入至少 2 个字符开始检索（每类最多显示 5 条，支持上下键与回车直达）。
          </p>
        ) : loading ? (
          <p className="muted mt8">正在搜索…</p>
        ) : !flatItems.length ? (
          <p className="muted mt8">未找到匹配记录。</p>
        ) : (
          searchGroupLabels.map(([k, title]) => {
            const list = groups[k] || [];
            if (!list.length) return null;
            return (
              <div key={k}>
                <div className="cmdk-group-title">{title}</div>
                {list.map((item) => {
                  const idx = flatItems.findIndex(
                    (f) => f.kind === item.kind && f.id === item.id,
                  );
                  return (
                    <button
                      type="button"
                      key={`${item.kind}:${item.id}`}
                      role="option"
                      aria-selected={idx === activeIndex}
                      className={`cmdk-item ${idx === activeIndex ? "active" : ""}`}
                      onMouseEnter={() => setActiveIndex(idx)}
                      onClick={() => onSelect(item)}
                    >
                      <div>
                        <strong>{item.label}</strong>
                        <small>{item.sub}</small>
                      </div>
                      <span className="muted">直达 →</span>
                    </button>
                  );
                })}
              </div>
            );
          })
        )}
      </div>
    </Modal>
  );
}
function TicketBell({
  navigate,
  onCount,
}: {
  navigate: (view: string) => void;
  onCount?: (n: number) => void;
}) {
  const [unread, setUnread] = useState(0);
  useEffect(() => {
    let stopped = false;
    const load = () => {
      api("/api/tickets")
        .then((d) => {
          if (!stopped) {
            const count = Math.max(0, Number(d?.unreadCount) || 0);
            setUnread(count);
            onCount?.(count);
          }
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
