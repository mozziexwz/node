import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";

// Synthetic API interception against the real local built web bundle only.
// Uses RFC 5737 test addresses; never contacts external hosts or real accounts.
const base = process.env.MSBOOST_TEST_URL || "http://127.0.0.1:8080";
assert.match(base, /^http:\/\/(127\.0\.0\.1|localhost):\d+$/);

test(
  "v2.19.0 UI/UX upgrade: admin operations, Ctrl+K search, hop status, mobile cards and member flows",
  { timeout: 120000 },
  async (t) => {
    const browser = await chromium.launch({
      headless: true,
      ...(process.platform === "win32" ? { channel: "chrome" } : {}),
    });

    async function launchApp({
      role = "admin",
      signedIn = true,
      path = "/#home",
      handlers = {},
    } = {}) {
      const page = await browser.newPage({
        baseURL: base,
        viewport: { width: 1440, height: 1000 },
      });
      page.setDefaultTimeout(7000);
      const errors = [],
        unexpected = [],
        requests = [];
      let isSignedIn = signedIn;
      const now = Date.now();
      const user = {
        id: role === "admin" ? "admin-1" : "member-1",
        email: role === "admin" ? "10000001@qq.com" : "10000002@qq.com",
        role,
        status: "active",
        emailVerifiedAt: now - 3600000,
        balanceCents: 2500,
        expiresAt: now + 15 * 86400000,
        trafficTotal: 20 * 1e9,
        trafficUsed: 5 * 1e9,
        rateMbps: 10,
      };
      page.on("pageerror", (e) => errors.push(e.message));
      await page.route("**/*", async (route) => {
        const req = route.request();
        const url = new URL(req.url());
        if (url.origin !== base) {
          unexpected.push("external " + url.href);
          return route.abort();
        }
        if (!url.pathname.startsWith("/api/")) return route.continue();
        const key = `${req.method()} ${url.pathname}`;
        requests.push({ method: req.method(), path: url.pathname, search: url.search });
        if (handlers[key]) {
          const out = await handlers[key](req, url);
          if (out !== undefined) return route.fulfill(out);
        }
        if (handlers[url.pathname]) {
          const out = await handlers[url.pathname](req, url);
          if (out !== undefined) return route.fulfill(out);
        }
        if (url.pathname === "/api/me") {
          return route.fulfill(
            isSignedIn
              ? { json: { user, csrfToken: "synthetic-csrf" } }
              : { status: 401, json: { error: "未登录" } },
          );
        }
        if (url.pathname === "/api/auth/login" && req.method() === "POST") {
          isSignedIn = true;
          return route.fulfill({ json: { user } });
        }
        if (url.pathname === "/api/settings") {
          return route.fulfill({
            json: {
              settings: {
                register: true,
                deploy: true,
                relay: true,
                dd: true,
                publicArticles: true,
                relayCodes: { enabled: true, maxTtlHours: 72, maxUses: 10, maxActive: 5, rateMinMbps: 1, rateMaxMbps: 10, defaultRateMbps: 5 },
              },
            },
          });
        }
        if (url.pathname === "/api/public/launcher")
          return route.fulfill({ json: { launcher: {}, localApp: {} } });
        if (url.pathname === "/api/tickets" && req.method() === "GET")
          return route.fulfill({ json: { tickets: [], unreadCount: 0 } });
        if (url.pathname === "/api/admin/overview" && role === "admin")
          return route.fulfill({ json: {} });
        unexpected.push(`${req.method()} ${url.pathname}${url.search}`);
        return route.fulfill({ status: 500, json: { error: "Unexpected fixture path" } });
      });
      await page.goto(path);
      return { page, errors, unexpected, requests, setSignedIn: (v) => { isSignedIn = v; } };
    }

    try {
      await t.test(
        "admin D1: sidebar badges, clickable overview KPIs, Ctrl+K global search, agents linkage, degraded guidance, hop-status, tunnels presets, tickets, users, settings, backups, audit & 375px mobile cards",
        async () => {
          const now = Date.now();
          const agents = [
            {
              id: "agent-entry-1234567890abcdef1234567890abcdef",
              name: "东京入口 A",
              address: "198.51.100.11",
              addresses: ["198.51.100.11"],
              online: true,
              enabled: true,
              protocolVersion: 2,
              portRanges: [{ start: 20000, end: 21000 }],
              accountingDegraded: true,
              enrollmentAllowed: false,
            },
            {
              id: "agent-exit-abcdef1234567890abcdef1234567890ab",
              name: "大阪出口 B",
              address: "203.0.113.22",
              addresses: ["203.0.113.22"],
              online: true,
              enabled: true,
              protocolVersion: 2,
              portRanges: [{ start: 30000, end: 31000 }],
              accountingDegraded: false,
              enrollmentAllowed: false,
            },
          ];
          const routes = [
            {
              id: "route-ix-1",
              name: "沪日专线隧道",
              type: "tunnel",
              level: 2,
              rateMbps: 10,
              enabled: true,
              online: true,
              requireFront: true,
              allowAnyFrontSource: true,
              allowAnyHopSource: true,
              entryAgentId: agents[0].id,
              entryAddresses: ["198.51.100.11"],
              hops: [],
              exit: { agentIds: [agents[1].id], protocol: "tls", strategy: "round" },
              legacyEntryBillingRuleCount: 1,
            },
          ];
          const rules = [
            {
              id: "rule-demo-1",
              userId: "u-2",
              userEmail: "10000002@qq.com",
              routeId: "route-ix-1",
              routeName: "沪日专线隧道",
              state: "active",
              syncState: "active",
              targetHost: "192.0.2.50",
              targetPort: 25565,
              version: 3,
              createdAt: now - 3600000,
              hasFront: true,
              effectiveRateMbps: 10,
              appliedRateMbps: 10,
              inputBytes: 1200000,
              outputBytes: 3400000,
              segments: [
                {
                  agentId: agents[0].id,
                  agentName: "东京入口 A",
                  stageRole: "entry",
                  billing: false,
                  allowedSourcesMode: "any",
                  allowedSourcesSummary: "不限源 IP",
                  runtime: { listenPort: 20100, rateMbps: 10, billing: false },
                  ackState: "ready",
                  firewallStatus: "ready",
                },
                {
                  agentId: agents[1].id,
                  agentName: "大阪出口 B",
                  stageRole: "exit",
                  billing: true,
                  allowedSourcesMode: "any",
                  allowedSourcesSummary: "不限源 IP",
                  runtime: { listenPort: 30200, rateMbps: 10, billing: true },
                  ackState: "ready",
                  firewallStatus: "ready",
                },
              ],
            },
          ];
          let tickets = [
            {
              id: "ticket-1",
              userId: "u-2",
              userEmail: "10000002@qq.com",
              title: "线路延迟咨询",
              status: "open",
              unread: true,
              createdAt: now - 600000,
              lastReplyAt: now - 300000,
              lastReplyRole: "user",
              replyCount: 1,
              replies: [{ role: "user", body: "请问日本线路如何选择？", createdAt: now - 600000 }],
            },
          ];
          const users = [
            {
              id: "u-2",
              email: "10000002@qq.com",
              role: "member",
              status: "active",
              emailVerifiedAt: now - 86400000,
              balanceCents: 1500,
              expiresAt: now + 10 * 86400000,
              trafficTotal: 10 * 1e9,
              trafficUsed: 2 * 1e9,
              rateMbps: 10,
              level: 2,
              createdAt: now - 10 * 86400000,
            },
          ];
          let userActionCalls = 0;
          const { page, errors, unexpected, requests } = await launchApp({
            role: "admin",
            path: "/#home",
            handlers: {
              "GET /api/admin/overview": () => ({
                json: {
                  users: 12,
                  tasks: 34,
                  routes: 1,
                  orders: 8,
                  tickets: 1,
                  activeMembers: 5,
                  paidReviewOrders: 1,
                  refundPendingOrders: 1,
                  openPaymentConflicts: 1,
                  openTickets: 1,
                  unreadTickets: 2,
                  onlineAgents: 1,
                  totalAgents: 2,
                  abnormalAgents: 1,
                  degradedAgents: 1,
                  legacyBillingTunnels: 1,
                  onlineExecutors: 1,
                  totalExecutors: 1,
                  monthPaidOrders: 4,
                  monthPaidCents: 4800,
                },
              }),
              "GET /api/tickets": () => ({
                json: { tickets, unreadCount: tickets.filter((x) => x.unread).length },
              }),
              "POST /api/tickets/ticket-1/read": () => {
                tickets = tickets.map((x) => ({ ...x, unread: false }));
                return { json: { ok: true, unreadCount: 0 } };
              },
              "POST /api/tickets/ticket-1/replies": (req) => {
                const body = req.postDataJSON().body;
                tickets = tickets.map((x) =>
                  x.id === "ticket-1"
                    ? {
                        ...x,
                        unread: false,
                        lastReplyRole: "admin",
                        replyCount: x.replies.length + 1,
                        replies: [
                          ...x.replies,
                          {
                            id: `r-${x.replies.length + 1}`,
                            admin: true,
                            author: "10000001@qq.com",
                            body,
                            createdAt: Date.now(),
                          },
                        ],
                      }
                    : x,
                );
                return { json: { ok: true, ticket: tickets[0] } };
              },
              "GET /api/admin/search": (_req, url) => {
                const q = url.searchParams.get("q") || "";
                return {
                  json: {
                    query: q,
                    groups: {
                      users: [
                        {
                          kind: "user",
                          id: "u-2",
                          label: "10000002@qq.com",
                          sub: "L2 · 正常",
                          view: "users",
                          filter: { q: "10000002@qq.com" },
                        },
                      ],
                      rules: [
                        {
                          kind: "rule",
                          id: "rule-demo-1",
                          label: "rule-demo-1",
                          sub: "沪日专线隧道 · 10000002@qq.com",
                          view: "rules",
                          filter: { q: "rule-demo-1" },
                        },
                      ],
                    },
                  },
                };
              },
              "GET /api/admin/relay-agents": () => ({ json: { agents } }),
              "GET /api/admin/routes": () => ({ json: { routes } }),
              "GET /api/admin/user-rules": () => ({ json: { rules } }),
              "GET /api/admin/relay-accounting": () => ({ json: { periods: [], reviewBytes: 0, reviewSamples: 0, degradedAgents: 1 } }),
              "GET /api/admin/user-rules/rule-demo-1/hop-status": () => ({
                json: {
                  ruleId: "rule-demo-1",
                  routeName: "沪日专线隧道",
                  state: "active",
                  syncState: "active",
                  legacyEntryBilling: false,
                  targetProbe: {
                    hasData: true,
                    ok: true,
                    latencyMs: 22,
                    summary: "22 ms",
                  },
                  hops: [
                    {
                      index: 1,
                      agentId: agents[0].id,
                      agentName: "东京入口 A",
                      stageRole: "entry",
                      online: true,
                      listenPort: 20100,
                      rateMbps: 10,
                      ackState: "ready",
                      configGeneration: 3,
                      appliedGeneration: 3,
                      runtimeHashMatch: true,
                      firewallStatus: "ready",
                      billing: false,
                      allowedSourcesMode: "any",
                      allowedSourcesSummary: "不限源 IP",
                      healthy: false,
                      diagnosis: "节点处于计量降级",
                    },
                    {
                      index: 2,
                      agentId: agents[1].id,
                      agentName: "大阪出口 B",
                      stageRole: "exit",
                      online: true,
                      listenPort: 30200,
                      rateMbps: 10,
                      ackState: "ready",
                      configGeneration: 3,
                      appliedGeneration: 3,
                      runtimeHashMatch: true,
                      firewallStatus: "ready",
                      billing: true,
                      allowedSourcesMode: "any",
                      allowedSourcesSummary: "不限源 IP",
                      healthy: true,
                      diagnosis: "运行与防火墙状态正常",
                    },
                  ],
                  recommendations: ["节点 东京入口 A 处于计量降级，请先停止该节点全部规则后退役或重装。"],
                },
              }),
              "GET /api/admin/users": () => ({ json: { users } }),
              "PATCH /api/admin/users/u-2": () => {
                userActionCalls++;
                return { json: { ok: true } };
              },
              "GET /api/admin/orders": () => ({ json: { orders: [] } }),
              "GET /api/admin/payment-conflicts": () => ({ json: { conflicts: [] } }),
              "GET /api/admin/settings": () => ({
                json: {
                  register: true,
                  deploy: true,
                  relay: true,
                  dd: true,
                  limits: {},
                },
              }),
              "GET /api/admin/backups": () => ({ json: { backups: [] } }),
              "GET /api/admin/whole-site-backups": () => ({ json: { runs: [], alerts: {} } }),
              "GET /api/admin/backup-plan": () => ({ json: { enabled: true, mode: "daily", time: "03:30", keep: 7 } }),
              "GET /api/admin/backup-targets": () => ({ json: { targets: [] } }),
              "GET /api/admin/backup-capacity": () => ({ json: { estimatedPackedBytes: 2048, maxPackedBytes: 104857600, remainingContentBytes: 83885056, status: "normal" } }),
              "GET /api/admin/audit": () => ({
                json: {
                  total: 1,
                  events: [
                    {
                      id: "ev-1",
                      createdAt: now - 10000,
                      source: "commerce",
                      actorEmail: "10000001@qq.com",
                      action: "relay_route.hop_sources",
                      target: "route-ix-1",
                      detail: "allowAnyHopSource=true",
                    },
                  ],
                },
              }),
            },
          });
          try {
            // D1.0 & D1.1: Sidebar badges + clickable Overview KPI cards + operational alert bar
            await expect(page.locator(".sidebar .nav-badge", { hasText: "1 异常" })).toBeVisible();
            await expect(page.locator(".sidebar .nav-badge", { hasText: "1 旧规则" })).toBeVisible();
            await expect(page.locator(".sidebar .nav-badge", { hasText: "3 待核对" })).toBeVisible();
            await expect(page.locator("main")).toContainText("1 台异常节点");
            await expect(page.locator("main")).toContainText("1 条隧道含旧入口计费规则");
            await expect(page.locator("button.stat.clickable").first()).toBeVisible();

            // D1.8: Ctrl+K global search palette
            await page.keyboard.press("Control+k");
            const cmdk = page.getByRole("dialog");
            await expect(cmdk).toContainText("全局快捷搜索");
            const searchInput = cmdk.getByLabel("全局搜索关键词");
            await searchInput.fill("1000");
            await expect(cmdk.getByRole("option", { name: /10000002@qq\.com/ }).first()).toBeVisible();
            // Select second option (rule-demo-1) via keyboard ArrowDown + Enter
            await searchInput.press("ArrowDown");
            await searchInput.press("Enter");
            await expect(page).toHaveURL(/#rules$/);
            // Trigger Ctrl+K again while ALREADY on #rules to verify same-page filter refresh & cleanup
            await page.keyboard.press("Control+k");
            const cmdkSame = page.getByRole("dialog");
            const searchInputSame = cmdkSame.getByLabel("全局搜索关键词");
            await searchInputSame.fill("1000");
            await expect(cmdkSame.getByRole("option", { name: /10000002@qq\.com/ }).first()).toBeVisible();
            await searchInputSame.press("ArrowDown");
            await searchInputSame.press("Enter");
            await expect(page).toHaveURL(/#rules$/);
            const leftoverFilter = await page.evaluate(() => sessionStorage.getItem("msboost-page-filter:rules"));
            assert.equal(leftoverFilter, null, "same-page Ctrl+K jump must consume and clear pending page filter");

            // D1.4: AdminRules shows real agentName (not 40-char hash) in details + read-only hop-status check
            const rulesTable = page.locator(".card.flush table");
            await expect(rulesTable).toContainText("10000002@qq.com");
            await expect(rulesTable).toContainText("沪日专线隧道");
            await rulesTable.locator("tbody tr").first().getByRole("button", { name: "详情" }).click();
            const ruleDialog = page.getByRole("dialog");
            await expect(ruleDialog).toContainText("东京入口 A");
            await expect(ruleDialog).toContainText("大阪出口 B");
            await expect(ruleDialog).not.toContainText("agent-entry-1234567890abcdef");
            await ruleDialog.getByRole("button", { name: "逐跳状态体检" }).click();
            const hopPanel = ruleDialog.getByLabel("逐跳状态体检结果");
            await expect(hopPanel).toContainText("东京入口 A");
            await expect(hopPanel).toContainText("节点处于计量降级");
            await expect(hopPanel).toContainText("22 ms");
            await expect(hopPanel).toContainText("先停止该节点全部规则");
            await ruleDialog.getByRole("button", { name: "关闭窗口" }).click();
            assert.ok(
              requests.some((r) => r.method === "GET" && r.path === "/api/admin/user-rules/rule-demo-1/hop-status"),
              "hop-status must be GET only",
            );

            // D1.2: Agents page impact linkage + AccountingDegraded read-only guidance (no clear button!)
            await page.locator(".sidebar").getByRole("button", { name: /节点/ }).click();
            await expect(page.locator("table")).toContainText("沪日专线隧道");
            await expect(page.locator("table")).toContainText("计量降级");
            await expect(page.locator("table")).toContainText("先停止 / 撤销该节点全部规则");
            await expect(page.getByRole("button", { name: /清除.*降级|解除.*降级/ })).toHaveCount(0);
            await page.locator("table").getByRole("button", { name: "受影响规则：1 条" }).first().click();
            await expect(page).toHaveURL(/#rules$/);
            await expect(page.locator("main")).toContainText("东京入口 A");

            // D1.3: Tunnels list badges + presets + topology bar + default enabled
            await page.locator(".sidebar").getByRole("button", { name: /隧道/ }).click();
            await expect(page.locator("table")).toContainText("1 条旧入口计费规则");
            await page.getByRole("button", { name: "新增隧道" }).click();
            const tunnelDialog = page.getByRole("dialog");
            await expect(tunnelDialog.getByLabel(/运行隧道/)).toBeChecked();
            await tunnelDialog.getByRole("button", { name: "IX 动态 NAT 多级隧道" }).click();
            await expect(tunnelDialog.locator(".topo-bar")).toBeVisible();
            await expect(tunnelDialog.getByLabel(/跳间不限制下游源 IP/)).toBeChecked();
            await tunnelDialog.getByRole("button", { name: "关闭窗口" }).click();

            // D1.5: Tickets userEmail column + in-place reply keeping modal open
            await page.locator(".sidebar").getByRole("button", { name: /工单/ }).click();
            await expect(page.getByRole("columnheader", { name: "提交用户" })).toBeVisible();
            await expect(page.locator("table")).toContainText("10000002@qq.com");
            await page.getByRole("button", { name: "查看 / 回复" }).click();
            const ticketDialog = page.getByRole("dialog");
            await ticketDialog.locator("textarea").fill("建议优先使用沪日专线隧道。");
            await ticketDialog.getByRole("button", { name: "发送回复" }).click();
            await expect(ticketDialog).toBeVisible();
            await expect(ticketDialog).toContainText("建议优先使用沪日专线隧道。");
            await expect(ticketDialog.locator("textarea")).toHaveValue("");
            await ticketDialog.getByRole("button", { name: "关闭窗口" }).click();

            // D1.6: Users filters + ConfirmModal (not window.confirm) + quick jump
            await page.locator(".sidebar").getByRole("button", { name: "用户管理" }).click();
            let nativeConfirmCalled = false;
            page.on("dialog", async (d) => {
              nativeConfirmCalled = true;
              await d.dismiss();
            });
            await page.locator("tbody tr").first().getByRole("button", { name: "暂停" }).click();
            const confirmDialog = page.getByRole("dialog");
            await expect(confirmDialog).toContainText("确认暂停");
            await confirmDialog.getByRole("button", { name: "确认暂停" }).click();
            assert.equal(nativeConfirmCalled, false);
            assert.equal(userActionCalls, 1);
            await page.locator("tbody tr").first().getByRole("button", { name: "查看订单" }).click();
            await expect(page).toHaveURL(/#orders$/);
            await expect(page.getByLabel("兑换编号 / 邮箱 / 交易号")).toHaveValue("10000002@qq.com");

            // D1.7: Settings 5 groups + dirty badge; Backups dynamic schedule; Audit Chinese labels
            await page.locator(".sidebar").getByRole("button", { name: "系统设置" }).click();
            await expect(page.locator(".settings-group")).toHaveCount(5);
            await page.locator(".setting-list input[type='checkbox']").first().click();
            await expect(page.locator("main")).toContainText("有未保存修改");

            await page.locator(".sidebar").getByRole("button", { name: "备份与恢复" }).click();
            await page.getByRole("button", { name: "业务备份计划" }).click();
            await page.getByLabel("频率").selectOption("weekly");
            await expect(page.getByLabel("每周指定日")).toBeVisible();
            await page.getByLabel("频率").selectOption("hours");
            await expect(page.getByLabel("小时间隔")).toBeVisible();
            await expect(page.getByLabel("每周指定日")).toHaveCount(0);

            await page.locator(".sidebar").getByRole("button", { name: "系统审计日志" }).click();
            await expect(page.locator("table")).toContainText("切换跳间源 IP 策略");
            await expect(page.locator("table")).toContainText("relay_route.hop_sources");

            // D1.9: Mobile 375px quickbar + data-label cards + no overflow + no [object Object]
            await page.setViewportSize({ width: 375, height: 812 });
            await expect(page.locator(".mobile-quickbar")).toBeVisible();
            const badLabels = await page.evaluate(() =>
              [...document.querySelectorAll("td[data-label]")].filter((td) =>
                String(td.getAttribute("data-label")).includes("[object"),
              ).length,
            );
            assert.equal(badLabels, 0);
            assert.equal(
              await page.evaluate(() => document.documentElement.scrollWidth > innerWidth),
              false,
              "audit page overflows at 375px",
            );

            assert.deepEqual(unexpected, []);
            assert.deepEqual(errors, []);
          } finally {
            await page.close();
          }
        },
      );

      await t.test(
        "member & public D2: Routes step strip + live traffic + UDP banner + front delete modal, Wallet/Plans links & clear, Relay Enter query & tab persistence, Tools cleanup prefill, Auth rules, PaymentReturn URL cleanup & News search",
        async () => {
          let previewCalls = 0,
            redeemCalls = 0,
            walletRedeems = 0;
          const { page, errors, unexpected, requests } = await launchApp({
            role: "member",
            path: "/#routes",
            handlers: {
              "GET /api/routes": () => ({
                json: {
                  routes: [
                    { id: "r1", name: "日本线路 A", level: 2, rateMbps: 10, online: true, requireFront: true },
                    { id: "r2", name: "新加坡线路 B", level: 2, rateMbps: 10, online: true, requireFront: false },
                  ],
                  userRateMbps: 10,
                },
              }),
              "GET /api/user/rules": () => ({
                json: {
                  rules: [
                    {
                      id: "rule-1",
                      routeId: "r1",
                      routeName: "日本线路 A",
                      state: "active",
                      syncState: "active",
                      targetHost: "192.0.2.88",
                      targetPort: 25565,
                      hasFront: true,
                      frontHost: "198.51.100.77",
                      frontTaskId: "task-front-1",
                      udp: "on",
                      effectiveRateMbps: 10,
                      appliedRateMbps: 10,
                      inputBytes: 1000000,
                      outputBytes: 2000000,
                    },
                  ],
                  userRateMbps: 10,
                  userTrafficUsed: 6 * 1e9,
                  userTrafficTotal: 20 * 1e9,
                },
              }),
              "GET /api/user/traffic": () => ({
                status: 500,
                json: { error: "用户流量监控暂时关闭" },
              }),
              "GET /api/plans": () => ({ json: { plans: [], purchasedCounts: {} } }),
              "GET /api/payment-channels": () => ({ json: { channels: [] } }),
              "GET /api/wallet": () => ({ json: { balanceCents: 2500 + walletRedeems * 1000, ledger: [] } }),
              "POST /api/wallet/redeem": () => {
                walletRedeems++;
                return { json: { balanceCents: 2500 + walletRedeems * 1000 } };
              },
              "GET /api/tasks": () => ({ json: { tasks: [], limits: { relay: { minutes: 15, count: 5, remaining: 5 }, deploy: { minutes: 15, count: 5, remaining: 5 } } } }),
              "GET /api/relay-codes": () => ({ json: { codes: [], stats: { active: 0, maxActive: 5 } } }),
              "POST /api/relay-codes/preview": () => {
                previewCalls++;
                return {
                  json: {
                    ownerMasked: "5566****@qq.com",
                    serverMasked: "198.*.*.152",
                    os: "Debian 12",
                    maxUses: 3,
                    remaining: 2,
                    expiresAt: Date.now() + 86400000,
                    rateMbps: 5,
                    usable: true,
                  },
                };
              },
              "POST /api/relay-codes/redeem": () => {
                redeemCalls++;
                return { json: { id: "t-redeem" } };
              },
              "GET /api/orders/order-done-99": () => ({
                json: {
                  id: "order-done-99",
                  plan: { name: "月度权益" },
                  amountCents: 1200,
                  state: "paid",
                },
              }),
              "GET /api/orders": () => ({ json: { orders: [] } }),
            },
          });
          try {
            // D2.1: Live traffic progress bar (from /api/user/rules without polling /api/user/traffic), 3-step strip, UDP green download notice, front cleanup delete modal
            await expect(page.getByRole("progressbar", { name: "流量已用比例" })).toHaveAttribute("aria-valuenow", "30");
            assert.equal(
              requests.filter((r) => r.path === "/api/user/traffic").length,
              0,
              "Routes page must not poll /api/user/traffic",
            );
            await expect(page.locator(".step-strip")).toContainText("3. 全链路就绪");
            await expect(page.locator(".notice.green")).toContainText("UDP 已就绪，请重新下载配置");
            await expect(page.getByRole("button", { name: "下载新版配置（含 UDP）" })).toBeVisible();
            await page.locator(".route-card").first().getByRole("button", { name: "删除" }).click();
            const delModal = page.getByRole("dialog");
            await expect(delModal).toContainText("建议先清理自备前置机残留");
            await expect(delModal.getByRole("button", { name: "打开前置机任务 / 定向清理" })).toBeVisible();
            await delModal.getByRole("button", { name: "取消" }).click();

            // D2.4: Plans <-> Wallet cross-links & Wallet code input clears after redeem
            await page.locator(".sidebar").getByRole("button", { name: "枫叶兑换" }).click();
            await page.getByRole("button", { name: /去我的枫叶/ }).click();
            await expect(page).toHaveURL(/#wallet$/);
            const codeInput = page.getByLabel("兑换码");
            await codeInput.fill("MSB-CARD-TEST");
            await page.getByRole("button", { name: "确认兑换" }).click();
            await expect(codeInput).toHaveValue("");
            assert.equal(walletRedeems, 1);
            await page.getByRole("button", { name: /去枫叶兑换权益/ }).click();
            await expect(page).toHaveURL(/#plans$/);

            // D2.2: Relay-code Enter queries preview (not redeem) & switching tabs preserves SSH form
            await page.locator(".sidebar").getByRole("button", { name: "配置中转服务器" }).click();
            const relayCodeInput = page.locator("#relay-code");
            await relayCodeInput.fill("MSB-AAAA-BBBB-CCCC");
            await relayCodeInput.press("Enter");
            await expect(page.locator(".code-preview")).toContainText("198.*.*.152");
            assert.equal(previewCalls, 1);
            assert.equal(redeemCalls, 0);

            await page.getByRole("tab", { name: /生成中转码/ }).click();
            await page.getByLabel("中转服务器地址").fill("198.51.100.55");
            await page.getByRole("tab", { name: /使用中转码/ }).click();
            await page.getByRole("tab", { name: /生成中转码/ }).click();
            await expect(page.getByLabel("中转服务器地址")).toHaveValue("198.51.100.55");

            // D2.2: Deploy ToolForm host reuse inside CleanupPanel
            await page.locator(".sidebar").getByRole("button", { name: "部署 MSBOOST" }).click();
            await page.locator(".tool-layout form").first().getByLabel("服务器 IP 地址").fill("203.0.113.99");
            const cleanup = page.getByTestId("cleanup-panel");
            await cleanup.locator(":scope > summary").click();
            await cleanup.getByRole("button", { name: /复用上方服务器信息/ }).click();
            await expect(cleanup.getByLabel("服务器 IP 地址")).toHaveValue("203.0.113.99");

            // D2.4: PaymentReturn replaceState clears ?order= query parameter after terminal state
            await page.goto("/?order=order-done-99#orders");
            const panel = page.getByRole("region", { name: "兑换返回结果" });
            await expect(panel).toContainText("兑换成功，权益已生效");
            await panel.getByRole("button", { name: "关闭提示" }).click();
            assert.equal(await page.evaluate(() => location.search), "");

            assert.deepEqual(unexpected, []);
            assert.deepEqual(errors, []);
          } finally {
            await page.close();
          }
        },
      );

      await t.test(
        "auth password hint, login checkbox redline, session-expiry hash recovery & public news search",
        async () => {
          const { page, errors, unexpected, requests } = await launchApp({
            role: "member",
            signedIn: false,
            path: "/#wallet",
            handlers: {
              "GET /api/wallet": () => ({ json: { balanceCents: 0, ledger: [] } }),
              "GET /api/public/home": () => ({ json: { site: { siteName: "MSBOOST" }, newsEnabled: true, home: {}, articles: [] } }),
              "GET /api/public/articles": () => ({
                json: {
                  enabled: true,
                  site: { siteName: "MSBOOST", newsTitle: "公告与教程" },
                  articles: [
                    { id: "a1", title: "沪日专线部署教程", category: "教程", summary: "多跳线路使用指南", createdAt: Date.now() },
                    { id: "a2", title: "维护通知", category: "公告", summary: "本周例行维护说明", createdAt: Date.now() },
                  ],
                },
              }),
            },
          });
          try {
            // Redline 9: login checkbox remains required
            await expect(page.getByRole("checkbox")).not.toBeChecked();
            await expect(page.getByRole("checkbox")).toHaveAttribute("required", "");

            // D2.3: Register shows full password rule matching validPassword
            await page.locator(".auth-tabs").getByRole("button", { name: "注册" }).click();
            await expect(page.locator("#register-password-requirements")).toContainText("不超过 72 字节");
            await expect(page.locator("#register-password-requirements")).toContainText("连续 6 位或更多数字");

            // Switch back to login and verify deep hash (#wallet) is preserved on login
            await page.locator(".auth-tabs").getByRole("button", { name: "登录" }).click();
            await page.getByLabel("QQ 邮箱").fill("10000002@qq.com");
            await page.getByLabel("密码", { exact: true }).fill("SafePass!Aa");
            await page.getByRole("checkbox").check();
            await page.locator("form").getByRole("button", { name: "登录", exact: true }).click();
            await expect(page).toHaveURL(/#wallet$/);

            // D2.4: Public /news keyword search
            await page.goto("/news");
            await expect(page.locator(".news-row")).toHaveCount(2);
            await page.getByLabel("搜索文章").fill("沪日专线");
            await expect(page.locator(".news-row")).toHaveCount(1);
            await expect(page.locator(".news-row")).toContainText("沪日专线部署教程");

            assert.deepEqual(unexpected, []);
            assert.deepEqual(errors, []);
          } finally {
            await page.close();
          }
        },
      );
    } finally {
      await browser.close();
    }
  },
);
